package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	Addr              string
	DatabaseURL       string
	AuthMode          string
	FirebaseProjectID string
	// ServiceToken lets a trusted backend assert a caller identity via
	// X-User-ID without holding that user's Firebase token. Dev only: empty
	// disables it, and production refuses to start with it set.
	ServiceToken string
	// ServiceAccounts and ServiceAudiences admit a production backend by its
	// Google ID token: issued to one of these service accounts, for one of
	// these audiences (this service's URLs). Empty disables the path.
	ServiceAccounts  []string
	ServiceAudiences []string
	CORSOrigins      []string
	// MigrateOnStart runs migrations before serving. It defaults to true
	// locally and is refused in production, where the API's role cannot run DDL
	// and a migrate job runs them first.
	MigrateOnStart bool
	// VoterMinProfileAge is how long a public profile must exist before its
	// owner may cast a competition ballot. nil means the variable was unset
	// and the store's own default applies — local stacks set it to 0 so a
	// freshly seeded account can vote.
	VoterMinProfileAge *time.Duration
	// RateLimitReads and RateLimitWrites bound requests per minute per caller.
	// nil means the service's own default; 0 disables that half.
	RateLimitReads  *int
	RateLimitWrites *int
}

func Load() (Config, error) {
	c := Config{
		Addr:              value("ADDR", ":8080"),
		DatabaseURL:       strings.TrimSpace(os.Getenv("DATABASE_URL")),
		AuthMode:          value("AUTH_MODE", "dev"),
		FirebaseProjectID: strings.TrimSpace(os.Getenv("FIREBASE_PROJECT_ID")),
		ServiceToken:      strings.TrimSpace(os.Getenv("SERVICE_TOKEN")),
		CORSOrigins:       splitList(os.Getenv("CORS_ORIGINS")),
		ServiceAccounts:   splitList(os.Getenv("SERVICE_ACCOUNTS")),
		ServiceAudiences:  splitList(os.Getenv("SERVICE_AUDIENCES")),
	}
	age, e := optionalDuration("VOTER_MIN_PROFILE_AGE")
	if e != nil {
		return Config{}, e
	}
	c.VoterMinProfileAge = age
	// Production serves as a role that cannot run DDL, and main checks that role
	// only when it does not migrate, so migrating is a local-only default.
	onCloudRun := OnCloudRun()
	migrateDefault := "true"
	if onCloudRun || c.AuthMode == "production" {
		migrateDefault = "false"
	}
	switch strings.ToLower(value("MIGRATE_ON_START", migrateDefault)) {
	case "true":
		c.MigrateOnStart = true
	case "false":
	default:
		return Config{}, fmt.Errorf("MIGRATE_ON_START must be true or false")
	}
	if c.RateLimitReads, e = optionalCount("RATE_LIMIT_READS_PER_MINUTE"); e != nil {
		return Config{}, e
	}
	if c.RateLimitWrites, e = optionalCount("RATE_LIMIT_WRITES_PER_MINUTE"); e != nil {
		return Config{}, e
	}
	if c.DatabaseURL == "" {
		return Config{}, fmt.Errorf("DATABASE_URL is required")
	}
	// The dev default trusts X-User-ID and X-Admin, so a deployed service has to
	// name its mode. Jobs serve no requests and need not.
	if set(os.Getenv("K_SERVICE")) && strings.TrimSpace(os.Getenv("AUTH_MODE")) != "production" {
		return Config{}, fmt.Errorf("AUTH_MODE=production is required on Cloud Run")
	}
	if c.MigrateOnStart && (onCloudRun || c.AuthMode == "production") {
		return Config{}, fmt.Errorf("MIGRATE_ON_START=true is for local use; run the migrate command as the schema owner instead")
	}
	if c.AuthMode != "dev" && c.AuthMode != "production" {
		return Config{}, fmt.Errorf("AUTH_MODE must be dev or production")
	}
	if c.AuthMode == "production" && c.FirebaseProjectID == "" {
		return Config{}, fmt.Errorf("FIREBASE_PROJECT_ID is required in production")
	}
	if c.AuthMode == "production" && c.ServiceToken != "" {
		return Config{}, fmt.Errorf("SERVICE_TOKEN is dev only; production admits services by SERVICE_ACCOUNTS")
	}
	if len(c.ServiceAccounts) > 0 && len(c.ServiceAudiences) == 0 {
		return Config{}, fmt.Errorf("SERVICE_AUDIENCES is required with SERVICE_ACCOUNTS")
	}
	return c, nil
}

// OnCloudRun reports whether this is a Cloud Run service revision or job.
func OnCloudRun() bool { return set(os.Getenv("K_SERVICE")) || set(os.Getenv("CLOUD_RUN_JOB")) }

func set(v string) bool { return strings.TrimSpace(v) != "" }

// optionalDuration parses a Go duration such as "24h" or "0", returning nil
// when the variable is unset. A malformed value is an error rather than a
// silent fallback: a typo in a security setting must stop the process, not
// quietly restore the default it was meant to change.
func optionalDuration(key string) (*time.Duration, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return nil, nil
	}
	d, e := time.ParseDuration(raw)
	if e != nil {
		return nil, fmt.Errorf("%s must be a duration such as 24h: %w", key, e)
	}
	if d < 0 {
		return nil, fmt.Errorf("%s must not be negative", key)
	}
	return &d, nil
}

// optionalCount parses a non-negative request count, returning nil when unset
// so the caller keeps its own default. 0 is a meaningful value — it turns a
// limit off — which is why this cannot use the empty string as the zero.
func optionalCount(key string) (*int, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return nil, nil
	}
	n, e := strconv.Atoi(raw)
	if e != nil || n < 0 {
		return nil, fmt.Errorf("%s must be a non-negative integer", key)
	}
	return &n, nil
}

func splitList(v string) []string {
	out := []string{}
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func value(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}
