# Graft for Go

Serve a few routes, jobs and commands of a Laravel PHP app ("Laravel Classic") from a [Laravel for Go](https://github.com/laravel/go-framework) app, and leave the rest in PHP for as long as you like. The PHP app stays in its own repo, unchanged; this app pins it by commit in `graft.lock`.

Laravel for Go serves every route it has claimed. Everything else falls through to the Laravel PHP app, which runs in the same process through [FrankenPHP](https://frankenphp.dev). Both apps share one database, one Redis, one session and one login, so a visitor never notices which side answered.

This module needs no changes to Laravel for Go. It plugs into the framework's own extension points: a `Bare` route, session, cache and queue drivers, and one middleware.

The PHP side is the Composer package [scalpels/graft](https://github.com/scalpels-app/graft-php): its `#[Ported]` attribute marks the PHP code Go now serves, and inside this app it sends those jobs to Go's queue and takes those commands off PHP's schedule. [graft-demo-go](https://github.com/scalpels-app/graft-demo-go) and [graft-demo-php](https://github.com/scalpels-app/graft-demo-php) are a working pair to copy, and deploy to Laravel Cloud.

## Packages

**`php`** runs the PHP app.

- `php.Boot` starts PHP and returns an `App` with two `http.Handler`s:
  - `Classic` boots Laravel for every request, like php-fpm, so code with Octane problems runs unchanged.
  - `Octane` sends a request to a Laravel Octane worker, which keeps the app booted. Routes opt in one at a time.
- `app artisan <command>` runs PHP's artisan with the embedded PHP, so the Go binary is the only CLI the app needs.
- It finds the PHP app in `GRAFT_PHP_APP`, or `.php-app` next to the binary or in the working directory, and sets `GRAFT_RUNTIME=go` and `GRAFT_QUEUE=go` for scalpels/graft.
- Octane routes run Octane's worker from the PHP app's `vendor/laravel/octane`, so the PHP app needs `laravel/octane` installed but no worker file of its own. Without it, they run in classic mode.
- PHP gets the visitor's scheme and IP from Go (`HTTPS`, `REMOTE_ADDR`), after Go has applied its own trusted proxies, so the PHP app needs no `trustProxies`.

**`graft`** (the module root) translates Laravel Classic's formats. Laravel for Go already matches Laravel Classic's encryption, cookies, signed URLs, bcrypt and CSRF; this package covers where the two differ:

| Piece | What it does |
| --- | --- |
| `SessionStore`, `RedisSessionStore` | Read and write Laravel Classic's session payloads, including the logged-in user, flash data, errors and old input |
| `RememberCookie` | Middleware that translates the `remember_web_*` cookie both ways |
| `CacheStore`, `RedisCacheStore` | Laravel Classic's cache, with values translated between JSON and PHP's `serialize()`, plus atomic increments, `add` and locks that work across both apps |
| `Queue`, `RedisQueue` | Run jobs Laravel Classic dispatched (PHP payloads are unserialized into the Go job's fields), and send failures to `failed_jobs` where `artisan queue:failed` and `queue:retry` see them |
| `Check` | The `graft:check` command: compares the two apps' config, flags PHP code changed after it was ported, and #[Ported] jobs, commands and routes that Go doesn't serve (or the reverse) |
| `ShareEnv`, `ConfigureDatabase`, `ConfigureRedis`, `CachePrefix` | Make both apps read the same settings: Laravel Cloud's `DATABASE_URL` and `REDIS_URL`, Laravel Classic's `REDIS_*` variables, cookie and cache-key names |

## Wiring it up

```go
// main.go
phpApp, stop := php.Boot(slog.Default())
defer stop()
laravel.Run(bootstrap.Options(phpApp))
```

```go
// bootstrap/app.go, inside laravel.Options
Routes: laravel.Routes{Web: routes.Web, Bare: routes.PHP(phpApp)},
Commands: append(commands.All, &graft.Check{Jobs: jobs.All, Commands: commands.All}),
Middleware: func(m *laravel.Middleware, cfg *config.Config) {
	m.Web.Append(graft.RememberCookie{}, auth.Session[models.User]{})
},
SessionStores: map[string]session.Store{"database": graft.SessionStore{}, "redis": graft.RedisSessionStore{}},
CacheStores: map[string]cache.Store{
	"database": graft.CacheStore{Table: "cache", LockTable: "cache_locks"},
	"redis":    graft.RedisCacheStore{},
},
QueueConnections: map[string]queue.Connection{
	// scalpels/graft sends the PHP jobs marked #[Ported] to the "go" queue
	"database": {Driver: graft.Queue{Table: "jobs", FailedTable: "failed_jobs", Connection: "database"}, Queue: graft.QueueName},
	"redis":    {Driver: graft.RedisQueue{FailedTable: "failed_jobs", Connection: "redis"}, Queue: graft.QueueName},
},
Configure: func(cfg *config.Config, env *config.Env) {
	cfg.Cache.Prefix = env.String("CACHE_PREFIX", graft.CachePrefix(env.String("APP_NAME", "Laravel")))
	graft.ConfigureRedis(cfg)
	graft.ConfigureDatabase(cfg)
},
```

```go
// routes/php.go: everything Go hasn't claimed goes to PHP
func PHP(app *php.App) func(route *routing.Router, cfg *config.Config) {
	return func(route *routing.Router, cfg *config.Config) {
		route.Handle("GET /guestbook", app.Octane) // opted in to Octane
		route.Handle("GET /login", app.Classic).Name("login")
		route.Handle("/", app.Classic)
		route.Handle("/{path...}", app.Classic)
	}
}
```

Building needs an embeddable, thread-safe PHP. Use a [php-embed](https://github.com/laravel-recipes/php-embed) release, and build with `CGO_ENABLED=1` and the tags `nowatcher,nomercure`.

## Requirements and limits

- **PHP app:** Laravel with PHP 8.4 or later, and `session.serialization` set to `json` (Laravel 13's default).
- **Shared storage:** PostgreSQL or MySQL, and optionally Redis. SQLite can't be shared, because two SQLite libraries in one process don't see each other's locks.
- **Auth:** the `web` session guard backed by the `users` table.
- **Not covered yet:**
  - other guards (Sanctum, `api`)
  - tagged cache
  - Redis Cluster
  - jobs Go pushes for a PHP worker to run
  - job chains and batches across the boundary
