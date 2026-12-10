// Package php runs the Laravel PHP application a Laravel for Go app is grafted onto,
// embedded in the same process through FrankenPHP. Routes the Go app hasn't
// claimed are handed to it.
package php

import (
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/dunglas/frankenphp"
)

// App serves the Laravel PHP app in two modes. Classic boots Laravel for
// every request, like php-fpm, so code that keeps state in statics or
// singletons behaves as it always has. Octane sends the request to a Laravel
// Octane worker that keeps the app booted between requests, which is much
// faster but only safe for code written for Octane. Routes opt in to Octane
// one at a time in the app's routes.
type App struct {
	Classic, Octane http.Handler
}

// octaneWorker is Laravel Octane's FrankenPHP worker script. Go runs it from
// the PHP app's vendor directory, so the PHP app needs laravel/octane
// installed but not Octane's public/frankenphp-worker.php stub.
const octaneWorker = "vendor/laravel/octane/bin/frankenphp-worker.php"

// Start boots PHP for the Laravel PHP app at basePath and starts
// octaneWorkers Laravel Octane workers; with none, or when the PHP app
// doesn't have laravel/octane, Octane routes run in classic mode too. Call
// the returned stop function on shutdown.
func Start(basePath string, octaneWorkers int, logger *slog.Logger) (*App, func(), error) {
	basePath, err := filepath.Abs(basePath)
	if err != nil {
		return nil, nil, err
	}
	public := filepath.Join(basePath, "public")
	server, err := frankenphp.NewServer(public, frankenphp.WithServerLogger(logger))
	if err != nil {
		return nil, nil, err
	}
	options := []frankenphp.Option{frankenphp.WithServer(server), frankenphp.WithLogger(logger)}
	worker := filepath.Join(basePath, octaneWorker)
	if _, err := os.Stat(worker); err != nil && octaneWorkers > 0 {
		logger.Info("laravel/octane isn't installed in the PHP app, so Octane routes run in classic mode")
		octaneWorkers = 0
	}
	if octaneWorkers > 0 {
		// Worker threads come out of the thread pool, so leave classic
		// requests the threads they had...
		options = append(options,
			frankenphp.WithNumThreads(4+octaneWorkers),
			frankenphp.WithWorkers(workerName, worker, octaneWorkers,
				frankenphp.WithWorkerEnv(map[string]string{"APP_BASE_PATH": basePath, "APP_PUBLIC_PATH": public})),
		)
	}
	if err := frankenphp.Init(options...); err != nil {
		return nil, nil, err
	}

	app := &App{Classic: handler(server, public, "", "php", logger)}
	app.Octane = app.Classic
	if octaneWorkers > 0 {
		app.Octane = handler(server, public, workerName, "php-octane", logger)
	}
	return app, frankenphp.Shutdown, nil
}

// workerName names the Octane worker, so requests reach it by name.
const workerName = "octane"

// handler serves files under public/ directly and sends every other request
// to public/index.php, keeping the original URI, like Laravel PHP's own nginx
// or Caddy config. With a worker, FrankenPHP hands the request to that
// worker instead, as Octane's Caddyfile does with try_files.
func handler(server *frankenphp.Server, public, worker, servedBy string, logger *slog.Logger) http.Handler {
	return &Handler{server: server, public: public, worker: worker, servedBy: servedBy, logger: logger, files: http.FileServer(http.Dir(public))}
}

// Handler hands requests to the PHP app. route:list shows the routes it
// serves as php.Handler.
type Handler struct {
	server                   *frankenphp.Server
	public, worker, servedBy string
	logger                   *slog.Logger
	files                    http.Handler
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" && filepath.Ext(r.URL.Path) != ".php" {
		if info, err := os.Stat(filepath.Join(h.public, filepath.FromSlash(filepath.Clean(r.URL.Path)))); err == nil && !info.IsDir() {
			w.Header().Set("X-Served-By", "php-static")
			h.files.ServeHTTP(w, r)
			return
		}
	}

	w.Header().Set("X-Served-By", h.servedBy)
	front := r.Clone(r.Context())
	front.URL.Path, front.URL.RawPath = "/index.php", ""
	options := []frankenphp.RequestOption{frankenphp.WithOriginalRequest(r), frankenphp.WithRequestEnv(visitor(front))}
	if h.worker != "" {
		options = append(options, frankenphp.WithWorkerName(h.worker))
	}
	if err := h.server.ServeHTTP(w, front, options...); err != nil {
		h.logger.Error("PHP request failed", "path", r.URL.Path, "error", err)
	}
}

// visitor tells PHP the visitor's scheme and address, so the PHP app needs
// no trusted proxies. Laravel for Go has already removed the forwarded
// headers of any proxy it doesn't trust (TRUSTED_PROXIES), so the ones left
// are safe to use. They are removed from PHP's copy of the request, so a
// PHP app that trusts proxies itself doesn't apply them twice.
func visitor(r *http.Request) map[string]string {
	env := map[string]string{}
	if strings.EqualFold(firstValue(r.Header.Get("X-Forwarded-Proto")), "https") {
		env["HTTPS"] = "on"
	}
	if chain := r.Header.Values("X-Forwarded-For"); len(chain) > 0 {
		hops := strings.Split(chain[len(chain)-1], ",")
		if ip := strings.TrimSpace(hops[len(hops)-1]); ip != "" {
			env["REMOTE_ADDR"] = ip
		}
	}
	for _, name := range []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Port", "X-Forwarded-Prefix", "X-Forwarded-Proto"} {
		r.Header.Del(name)
	}

	return env
}

func firstValue(header string) string {
	first, _, _ := strings.Cut(header, ",")
	return strings.TrimSpace(first)
}
