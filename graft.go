// Package graft lets a Laravel for Go app serve some of a Laravel PHP app's
// routes, jobs and commands while the PHP app ("Laravel Classic") serves the
// rest, in the same process. The two share sessions, logins, cache and
// queues. Laravel for Go already encrypts
// cookies and payloads the way Laravel Classic does; this package translates
// the parts whose formats differ: the session payload, the logged-in user's
// session keys, and the remember-me cookie.
//
// It supports Laravel Classic's database and redis drivers for sessions
// (with session.serialization set to json), the cache and queues, and the
// "web" session guard backed by the users table.
package graft

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"strings"

	"go.laravel.com/config"
	"go.laravel.com/crypt"
	"go.laravel.com/db"
)

// Laravel Classic's SessionGuard names its keys after the class:
// 'login_web_'.sha1(SessionGuard::class) and 'remember_web_'.sha1(...).
var (
	guardHash      = sha1Hex(`Illuminate\Auth\SessionGuard`)
	loginKey       = "login_web_" + guardHash
	rememberCookie = "remember_web_" + guardHash
)

const (
	passwordHashKey = "password_hash_web"
	usersTable      = "users"
)

// Laravel for Go's names for the same things.
const (
	goUserIDKey      = "_auth.web.id"
	goFingerprintKey = "_auth.web.fingerprint"
	goRememberCookie = "remember_web"
)

// signatures converts between the two frameworks' signatures of a user's
// password hash, which each puts in the session and the remember cookie so a
// password change logs out other devices. Laravel Classic signs with the raw
// APP_KEY string, "base64:" prefix included, and Laravel for Go with the
// decoded key bytes.
type signatures struct {
	classicKey []byte
	goKey      []byte
}

func signaturesFrom(ctx context.Context) (signatures, error) {
	encrypter, err := crypt.From(ctx)
	if err != nil {
		return signatures{}, err
	}
	return signatures{classicKey: []byte(config.From(ctx).App.Key), goKey: encrypter.Keys()[0]}, nil
}

// toGo re-signs a Laravel Classic signature for Laravel for Go. It returns ""
// when the signature doesn't match the user's current password hash, so the
// session or cookie stops authenticating, as it would in Laravel Classic.
func (s signatures) toGo(password, classic string) string {
	if !equal(sign(s.classicKey, password), classic) && !equal(password, classic) {
		return ""
	}
	return sign(s.goKey, password)
}

// toClassic is toGo in the other direction.
func (s signatures) toClassic(password, fingerprint string) string {
	if !equal(sign(s.goKey, password), fingerprint) {
		return ""
	}
	return sign(s.classicKey, password)
}

// passwordOf returns the password hash of the user with id, or "" when there
// is no such user.
func passwordOf(ctx context.Context, id string) (string, error) {
	type user struct{ Password string }
	users, err := db.Table(usersTable).Select("password").Where("id", "=", id).Limit(1).Get[user](ctx)
	if err != nil || len(users) == 0 {
		return "", err
	}
	return users[0].Password, nil
}

func sign(key []byte, value string) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(value))
	return hex.EncodeToString(mac.Sum(nil))
}

func equal(a, b string) bool {
	return hmac.Equal([]byte(a), []byte(b))
}

func sha1Hex(s string) string {
	sum := sha1.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

// ShareEnv gives Laravel Classic the settings a host such as Laravel Cloud
// sets for Laravel for Go: the database arrives as DATABASE_URL, which Laravel
// Classic reads as DB_URL, with DB_CONNECTION naming its driver. It also
// names the session cookie the way Laravel Classic does (APP_NAME's slug plus
// "-session"; Laravel for Go would add "_session"), so both apps share one
// session. Call it before PHP starts; variables already set, in the process
// or in the Go app's .env, win.
func ShareEnv() {
	// Laravel for Go exports .env later, when it starts; do it now so the
	// defaults below don't hide its values.
	_ = config.ReadEnv(".").Export()

	// Laravel for Go defaults to cookie sessions and an in-memory cache;
	// Laravel PHP's skeleton keeps both in the database. Start from the PHP
	// app's defaults, so the two share them unless told otherwise.
	for name, value := range map[string]string{"SESSION_DRIVER": "database", "CACHE_STORE": "database", "QUEUE_CONNECTION": "database"} {
		if os.Getenv(name) == "" {
			os.Setenv(name, value)
		}
	}
	if os.Getenv("SESSION_COOKIE") == "" {
		name := os.Getenv("APP_NAME")
		if name == "" {
			name = "laravel"
		}
		os.Setenv("SESSION_COOKIE", slug(name)+"-session")
	}
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		return
	}
	if os.Getenv("DB_URL") == "" {
		os.Setenv("DB_URL", url)
	}
	if os.Getenv("DB_CONNECTION") == "" {
		scheme, _, _ := strings.Cut(url, "://")
		switch scheme {
		case "postgres", "postgresql", "pgsql":
			os.Setenv("DB_CONNECTION", "pgsql")
		case "mysql", "mariadb":
			os.Setenv("DB_CONNECTION", scheme)
		}
	}
}

// ConfigureDatabase ignores a DB_CONNECTION that names one of Laravel
// Classic's connections, such as pgsql, rather than one of Laravel for Go's:
// both apps read it, and Laravel for Go then uses DATABASE_URL. Call it from
// Options.Configure.
func ConfigureDatabase(cfg *config.Config) {
	if _, ok := cfg.Database.Connections[cfg.Database.Default]; !ok {
		cfg.Database.Default = ""
	}
}

// Runtime is the name scalpels/graft knows this app by (GRAFT_RUNTIME), as
// in #[Ported(to: 'go')].
const Runtime = "go"

// QueueName is the queue Go's worker takes. scalpels/graft sends the PHP jobs
// marked #[Ported] there (GRAFT_QUEUE), and Go's own dispatches land there.
const QueueName = "go"

// PHPApp is the Laravel PHP app's directory: GRAFT_PHP_APP, or .php-app
// in the working directory, where graft.sh puts the locked commit.
func PHPApp() string {
	if path := os.Getenv("GRAFT_PHP_APP"); path != "" {
		return path
	}
	return ".php-app"
}
