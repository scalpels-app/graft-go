package graft

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/console"
)

// Check is the graft:check command. It compares the Go app with the PHP app
// it serves and fails when they disagree in a way that would break
// production: settings the two read differently, PHP code that changed after
// Go took it over, and routes, jobs or commands that one side ported and the
// other doesn't know about. Run it in CI and as the first deploy command.
//
// Register it with the app's jobs and commands:
//
//	Commands: append(commands.All, &graft.Check{Jobs: jobs.All, Commands: commands.All}),
type Check struct {
	Jobs     []any
	Commands []laravel.Command

	accept bool
}

func (*Check) Name() string { return "graft:check" }
func (*Check) Description() string {
	return "Check that the Go app and the Laravel PHP app it serves agree"
}

func (c *Check) Flags(flags *flag.FlagSet) {
	flags.BoolVar(&c.accept, "accept", false, "Record the current #[Ported] PHP code in graft.lock, after porting any change to Go")
}

// inspection is what the embedded PHP reports about the PHP app.
type inspection struct {
	PHP               string              `json:"php"`
	MissingExtensions map[string][]string `json:"missing_extensions"`
	GraftInstalled    bool                `json:"graft_installed"`
	Ported            []ported            `json:"ported"`
	Commands          []string            `json:"commands"`
	Routes            []struct {
		Method, URI, Action string
	} `json:"routes"`
	Config map[string]any `json:"config"`
}

type ported struct {
	To     []string `json:"to"`
	Kind   string   `json:"kind"`
	Class  string   `json:"class"`
	Method string   `json:"method"`
	Name   string   `json:"name"`
	Routes []string `json:"routes"`
	File   string   `json:"file"`
	Lines  string   `json:"lines"`
	Hash   string   `json:"hash"`
}

func (p ported) id() string {
	if p.Method != "" {
		return p.Class + "::" + p.Method
	}
	return p.Class
}

func (c *Check) Run(ctx context.Context, out *console.Console) error {
	php, err := inspect(ctx)
	if err != nil {
		return err
	}
	lock, err := ReadLock(LockFile)
	if err != nil {
		return err
	}
	goRoutes, err := routes(ctx)
	if err != nil {
		return err
	}

	if c.accept {
		lock.Ported = map[string]string{}
		for _, p := range php.Ported {
			lock.Ported[p.id()] = p.Hash
		}
		if err := lock.Write(LockFile); err != nil {
			return err
		}
		out.Successf("Recorded %d #[Ported] PHP pieces in %s.", len(php.Ported), LockFile)
	}

	var problems []string
	fail := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }

	c.checkConfig(config.From(ctx), php, fail)
	for ext, by := range php.MissingExtensions {
		fail("The embedded PHP %s has no %s extension, which %s requires. Build php-embed with it.", php.PHP, ext, strings.Join(by, ", "))
	}
	c.checkPorted(php, lock, goRoutes, fail)

	if len(problems) == 0 {
		out.Successf("The Go app and the PHP app agree (PHP %s, %d pieces ported).", php.PHP, len(php.Ported))
		return nil
	}
	for _, problem := range problems {
		out.Error(problem)
	}
	return console.Exit(1)
}

func (c *Check) checkConfig(cfg *config.Config, php *inspection, fail func(string, ...any)) {
	str := func(key string) string {
		if v, ok := php.Config[key]; ok && v != nil {
			return fmt.Sprint(v)
		}
		return ""
	}
	same := func(what, phpKey, phpValue, goValue string) {
		if phpValue != goValue {
			fail("%s differs: PHP's %s is %q, Go's is %q.", what, phpKey, phpValue, goValue)
		}
	}

	if str("app.key") != cfg.App.Key {
		fail("APP_KEY differs between the apps, so neither can read the other's cookies or sessions.")
	}
	if str("database.driver") == "sqlite" {
		fail("The PHP app uses SQLite. Two SQLite libraries in one process corrupt each other's files; use PostgreSQL or MySQL.")
	}
	same("The session driver", "session.driver", str("session.driver"), cfg.Session.Driver)
	same("The session cookie", "session.cookie", str("session.cookie"), cfg.Session.Cookie)
	same("The session lifetime", "session.lifetime", str("session.lifetime"), fmt.Sprint(int(cfg.Session.Lifetime.Minutes())))
	if s := str("session.serialization"); s != "" && s != "json" {
		fail("PHP's session.serialization is %q; Go reads only \"json\" (Laravel's default).", s)
	}
	if str("session.driver") == "database" {
		same("The sessions table", "session.table", str("session.table"), cfg.Session.Table)
	}
	same("The cache store", "cache.default", str("cache.default"), cfg.Cache.Store)
	same("The cache prefix", "cache.prefix", str("cache.prefix"), cfg.Cache.Prefix)
	same("The queue connection", "queue.default", str("queue.default"), cfg.Queue.Default)
	same("The Redis key prefix", "database.redis.options.prefix", str("database.redis.options.prefix"), env("REDIS_PREFIX", slug(cfg.App.Name)+"-database-"))
}

func (c *Check) checkPorted(php *inspection, lock *Lock, goRoutes []goRoute, fail func(string, ...any)) {
	if len(php.Ported) > 0 && !php.GraftInstalled {
		fail("The PHP app marks code #[Ported] but scalpels/graft isn't installed: composer require scalpels/graft.")
	}

	// PHP code changed after Go took it over: the change would never run.
	seen := map[string]bool{}
	for _, p := range php.Ported {
		seen[p.id()] = true
		switch recorded, ok := lock.Ported[p.id()]; {
		case !ok:
			fail("%s (%s:%s) is newly #[Ported]. Check the Go port matches it, then run `app graft:check --accept`.", p.id(), p.File, p.Lines)
		case recorded != p.Hash:
			fail("%s (%s:%s) changed in PHP after it was ported, and Go serves it in production. Port the change to Go, then run `app graft:check --accept`.", p.id(), p.File, p.Lines)
		}
	}
	for id := range lock.Ported {
		if !seen[id] {
			fail("%s is in graft.lock but no longer #[Ported] in PHP. If it was deleted or moved back to PHP, run `app graft:check --accept`.", id)
		}
	}

	// Jobs: Go runs the PHP classes it claims, and PHP sends exactly those.
	goJobs := map[string]bool{}
	for _, job := range c.Jobs {
		if named, ok := job.(interface{ JobName() string }); ok && strings.Contains(named.JobName(), `\`) {
			goJobs[named.JobName()] = true
		}
	}
	phpJobs := map[string]bool{}
	for _, p := range php.Ported {
		if p.Kind == "job" {
			phpJobs[p.Class] = true
			if !goJobs[p.Class] {
				fail("PHP sends %s to Go's queue (#[Ported]), but no Go job has JobName() %q.", p.Class, p.Class)
			}
		}
	}
	for name := range goJobs {
		if !phpJobs[name] {
			fail("Go runs %s, but PHP still queues it for its own worker. Mark the class #[Ported].", name)
		}
	}

	// Commands: a command both apps have runs twice on schedule unless PHP's
	// is #[Ported].
	goCommands := map[string]bool{}
	for _, command := range c.Commands {
		goCommands[command.Name()] = true
	}
	phpPorted := map[string]bool{}
	for _, p := range php.Ported {
		if p.Kind == "command" {
			phpPorted[p.Name] = true
			if !goCommands[p.Name] {
				fail("PHP's %s command is #[Ported], but Go has no %s command, so its schedule runs nowhere.", p.Name, p.Name)
			}
		}
	}
	for _, name := range php.Commands {
		if goCommands[name] && !phpPorted[name] && !builtin(name) {
			fail("Both apps have a %s command. Mark PHP's #[Ported] so its schedule doesn't run it too.", name)
		}
	}

	// Routes: Go serves what PHP marks, and PHP marks what Go serves.
	served := map[string]bool{}
	for _, route := range goRoutes {
		for _, method := range route.Methods {
			served[method+" "+pattern(route.URI)] = true
		}
	}
	marked := map[string]bool{}
	for _, p := range php.Ported {
		for _, route := range p.Routes {
			method, uri, _ := strings.Cut(route, " ")
			marked[method+" "+pattern(uri)] = true
			if !served[method+" "+pattern(uri)] {
				fail("%s is #[Ported] for %s, but Go has no %s route, so PHP still serves it.", p.id(), route, route)
			}
		}
	}
	for _, route := range php.Routes {
		key := route.Method + " " + pattern(route.URI)
		if served[key] && !marked[key] && route.URI != "/up" {
			fail("Go serves %s %s, which PHP's %s also handles. Mark it #[Ported].", route.Method, route.URI, route.Action)
		}
	}
}

// builtin reports whether a command name is one both frameworks ship or a
// starter app includes, such as inspire or artisan, rather than the app's own.
// The app's own commands are namespaced, like guestbook:stats.
func builtin(name string) bool {
	return !strings.Contains(name, ":")
}

var parameter = regexp.MustCompile(`\{[^}]*\}`)

// pattern normalises a route URI so Laravel PHP's and Go's compare:
// /posts/{post} and /posts/{id} are the same route.
func pattern(uri string) string {
	return "/" + strings.Trim(parameter.ReplaceAllString(uri, "{}"), "/")
}

// inspect runs the embedded PHP (php.Boot handles the hidden command) to
// read the PHP app.
func inspect(ctx context.Context) (*inspection, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, exe, "__graft-inspect")
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("read the PHP app at %s: %w\n%s%s", PHPApp(), err, stderr.String(), stdout.String())
	}
	var php inspection
	if err := json.Unmarshal(lastLine(stdout.Bytes()), &php); err != nil {
		return nil, fmt.Errorf("read the PHP app: %w\n%s", err, stdout.String())
	}
	// A PHP app that a Rust app also serves marks some code for Rust only.
	php.Ported = slices.DeleteFunc(php.Ported, func(p ported) bool { return !slices.Contains(p.To, Runtime) })
	return &php, nil
}

type goRoute struct {
	Methods []string `json:"methods"`
	URI     string   `json:"uri"`
	Handler string   `json:"handler"`
}

// routes lists the routes Go itself serves, leaving out the ones it hands to
// PHP and its health check.
func routes(ctx context.Context) ([]goRoute, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	output, err := exec.CommandContext(ctx, exe, "route:list", "--json").Output()
	if err != nil {
		return nil, fmt.Errorf("list Go's routes: %w", err)
	}
	var all []goRoute
	if err := json.Unmarshal(lastLine(output), &all); err != nil {
		return nil, fmt.Errorf("list Go's routes: %w", err)
	}
	return slices.DeleteFunc(all, func(r goRoute) bool {
		return strings.HasSuffix(r.Handler, "php.Handler") || r.Handler == "health check"
	}), nil
}

// lastLine is a command's JSON output, after any log lines before it.
func lastLine(output []byte) []byte {
	output = bytes.TrimSpace(output)
	if i := bytes.LastIndexByte(output, '\n'); i >= 0 {
		return output[i+1:]
	}
	return output
}
