package php

import (
	_ "embed"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"

	"github.com/dunglas/frankenphp"

	graft "github.com/scalpels-app/graft-go"
)

//go:embed inspect.php
var inspectScript []byte

// inspectCommand is the hidden command line that prints the PHP app's config,
// routes and #[Ported] code as JSON for graft:check (see Inspect).
const inspectCommand = "__graft-inspect"

// Boot readies the process for the Laravel PHP app and starts PHP. Call it
// first thing in main, then pass the App to the routes that fall through to
// PHP and call stop on shutdown:
//
//	phpApp, stop := php.Boot(slog.Default())
//	defer stop()
//	laravel.Run(bootstrap.Options(phpApp))
//
// It:
//   - shares the host's settings with PHP (graft.ShareEnv);
//   - finds php.ini and the PHP app (.php-app) next to the executable when
//     PHPRC and GRAFT_PHP_APP aren't set, as a deployed binary has them;
//   - tells the PHP app it runs inside Go (GRAFT_RUNTIME=go, and GRAFT_QUEUE,
//     the queue Go's worker takes), so scalpels/graft hands ported jobs and
//     scheduled commands to Go;
//   - runs `app artisan <command>` with the embedded PHP and exits, so this
//     binary is the only CLI the app needs;
//   - starts OCTANE_WORKERS (default 2) Laravel Octane workers, for the web
//     server only.
//
// It exits the process if PHP can't start.
func Boot(logger *slog.Logger) (app *App, stop func()) {
	graft.ShareEnv()
	if exe, err := os.Executable(); err == nil {
		for name, file := range map[string]string{"PHPRC": "php.ini", "GRAFT_PHP_APP": ".php-app"} {
			path := filepath.Join(filepath.Dir(exe), file)
			if _, err := os.Stat(path); err == nil && os.Getenv(name) == "" {
				os.Setenv(name, path)
			}
		}
	}
	for name, value := range map[string]string{"GRAFT_RUNTIME": graft.Runtime, "GRAFT_QUEUE": graft.QueueName} {
		if os.Getenv(name) == "" {
			os.Setenv(name, value)
		}
	}
	basePath := graft.PHPApp()

	if len(os.Args) > 1 && os.Args[1] == "artisan" {
		artisan := filepath.Join(basePath, "artisan")
		os.Exit(frankenphp.ExecuteScriptCLI(artisan, append([]string{os.Args[0], artisan}, os.Args[2:]...)))
	}
	if len(os.Args) > 1 && os.Args[1] == inspectCommand {
		os.Exit(inspect(basePath))
	}

	workers := 0
	if len(os.Args) < 2 || os.Args[1] == "serve" {
		workers = 2
		if n, err := strconv.Atoi(os.Getenv("OCTANE_WORKERS")); err == nil {
			workers = n
		}
	}

	app, stop, err := Start(basePath, workers, logger)
	if err != nil {
		logger.Error("start PHP", "error", err)
		os.Exit(1)
	}
	return app, stop
}

func inspect(basePath string) int {
	script, err := os.CreateTemp("", "graft-inspect-*.php")
	if err != nil {
		slog.Error("inspect the PHP app", "error", err)
		return 1
	}
	defer os.Remove(script.Name())
	if _, err := script.Write(inspectScript); err != nil {
		slog.Error("inspect the PHP app", "error", err)
		return 1
	}
	script.Close()

	return frankenphp.ExecuteScriptCLI(script.Name(), []string{os.Args[0], script.Name(), basePath})
}
