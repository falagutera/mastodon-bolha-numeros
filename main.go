// numeros.bolha.us: a one-page view of an instance's numbers, read from the
// Mastodon database (read-only) and its admin dashboard API, once an hour.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata" // the image has no zone files

	"gitlab.gutocarvalho.net/open/base/goweb/logkit"
	"gitlab.gutocarvalho.net/open/base/goweb/metrics"
)

type config struct {
	listen       string
	instance     string // public URL of the instance
	internal     *url.URL
	media        string // where media and avatars are served from
	dbHost       string
	dbPort       string
	dbName       string
	dbUser       string
	dbPassword   string
	dbSSLMode    string
	adminToken   string
	searchURL    string
	searchUser   string
	searchPass   string
	searchPrefix string
	loc          *time.Location
	every        time.Duration
	offset       time.Duration
	snapshotPath string

	// What the page calls things; see README "Your instance".
	name                    string // "bolha.us"; default: the instance's host
	usPT, usEN              string // "a bolha" / "the bubble"; default "{name}"
	headlinePT              string // raw HTML for the <h1>; default "{name} em <em>números</em>."
	headlineEN              string
	mediaStorage            string // shown as "Mídia (X)"
	backupNotePT            string // note under the backup cards
	backupNoteEN            string
	parentName, parentURL   string // "part of ..." in the footer
	metricsName, metricsURL string // the instance's traffic page, linked at the end of the public page

	platform []string // NUMEROS_PLATFORM: "kubernetes", optionally "rancher"

	// Sign-in, for /minhaconta and the public pages (off when clientID is empty).
	publicURL    string // this app's own URL, for the OAuth redirect
	clientID     string
	clientSecret string
	secret       []byte // signs the session cookie
	pagesPath    string // who turned on their public page

	metrics metrics.Config // the /metrics listener; off when empty
}

func env(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

func loadConfig() (config, error) {
	c := config{
		listen:       env("NUMEROS_LISTEN", ":8080"),
		instance:     strings.TrimRight(env("NUMEROS_INSTANCE", "https://bolha.us"), "/"),
		dbHost:       env("NUMEROS_DB_HOST", "127.0.0.1"),
		dbPort:       env("NUMEROS_DB_PORT", "5432"),
		dbName:       env("NUMEROS_DB_NAME", "mastodon_production"),
		dbUser:       env("NUMEROS_DB_USER", "numeros"),
		dbPassword:   os.Getenv("NUMEROS_DB_PASSWORD"),
		dbSSLMode:    env("NUMEROS_DB_SSLMODE", "disable"),
		adminToken:   os.Getenv("NUMEROS_ADMIN_TOKEN"),
		searchURL:    env("NUMEROS_SEARCH_URL", ""),
		searchUser:   env("NUMEROS_SEARCH_USER", ""),
		searchPass:   os.Getenv("NUMEROS_SEARCH_PASSWORD"),
		searchPrefix: env("NUMEROS_SEARCH_PREFIX", ""),
		snapshotPath: env("NUMEROS_SNAPSHOT", ""),
	}
	c.metrics.Listen = os.Getenv("NUMEROS_METRICS_LISTEN")
	if c.metrics.Check() != nil {
		return c, fmt.Errorf("NUMEROS_METRICS_LISTEN must be host:port or :port, got %q", c.metrics.Listen)
	}
	pub, _ := url.Parse(c.instance)
	c.name = env("NUMEROS_NAME", pub.Host)
	c.usPT, c.usEN = env("NUMEROS_US", c.name), env("NUMEROS_US_EN", c.name)
	c.headlinePT, c.headlineEN = env("NUMEROS_HEADLINE", ""), env("NUMEROS_HEADLINE_EN", "")
	c.mediaStorage = env("NUMEROS_MEDIA_STORAGE", "")
	c.backupNotePT, c.backupNoteEN = env("NUMEROS_BACKUP_NOTE", ""), env("NUMEROS_BACKUP_NOTE_EN", "")
	c.parentName, c.parentURL = env("NUMEROS_PARENT_NAME", ""), env("NUMEROS_PARENT_URL", "")
	if c.parentURL != "" {
		if p, err := url.Parse(c.parentURL); err != nil || p.Scheme != "https" || p.Host == "" {
			return c, fmt.Errorf("config: NUMEROS_PARENT_URL %q must be an https URL", c.parentURL)
		}
	}
	if c.metricsURL = env("NUMEROS_METRICS_URL", ""); c.metricsURL != "" {
		p, err := url.Parse(c.metricsURL)
		if err != nil || p.Scheme != "https" || p.Host == "" {
			return c, fmt.Errorf("config: NUMEROS_METRICS_URL %q must be an https URL", c.metricsURL)
		}
		c.metricsName = p.Host
	}
	c.platform = strings.Fields(strings.ReplaceAll(env("NUMEROS_PLATFORM", ""), ",", " "))
	for _, p := range c.platform {
		if p != "kubernetes" && p != "rancher" {
			return c, fmt.Errorf("config: NUMEROS_PLATFORM: unknown %q (kubernetes, rancher)", p)
		}
	}
	c.media = strings.TrimRight(env("NUMEROS_MEDIA_URL", c.instance+"/system"), "/")
	for _, u := range []string{c.instance, c.media} {
		if p, err := url.Parse(u); err != nil || p.Scheme != "https" || p.Host == "" {
			return c, fmt.Errorf("config: %q must be an https URL", u)
		}
	}
	if raw := env("NUMEROS_INTERNAL_URL", ""); raw != "" {
		p, err := url.Parse(raw)
		if err != nil || (p.Scheme != "http" && p.Scheme != "https") || p.Host == "" {
			return c, fmt.Errorf("config: NUMEROS_INTERNAL_URL %q is not a URL", raw)
		}
		c.internal = p
	}
	if c.dbPassword == "" {
		return c, errors.New("config: NUMEROS_DB_PASSWORD is not set")
	}
	c.clientID = env("NUMEROS_CLIENT_ID", "")
	if c.clientID != "" {
		c.clientSecret = os.Getenv("NUMEROS_CLIENT_SECRET")
		c.secret = []byte(os.Getenv("NUMEROS_SESSION_SECRET"))
		c.publicURL = strings.TrimRight(env("NUMEROS_PUBLIC_URL", ""), "/")
		c.pagesPath = env("NUMEROS_PAGES_FILE", "")
		if p, err := url.Parse(c.publicURL); err != nil || p.Scheme != "https" || p.Host == "" || p.Path != "" {
			return c, errors.New("config: NUMEROS_PUBLIC_URL must be this app's https URL, without a path")
		}
		switch {
		case c.clientSecret == "":
			return c, errors.New("config: NUMEROS_CLIENT_SECRET is not set")
		case len(c.secret) < 32:
			return c, errors.New("config: NUMEROS_SESSION_SECRET must be at least 32 bytes")
		case c.pagesPath == "":
			return c, errors.New("config: NUMEROS_PAGES_FILE is not set (a file on a persistent volume)")
		}
	}
	var err error
	if c.loc, err = time.LoadLocation(env("NUMEROS_TIMEZONE", "America/Sao_Paulo")); err != nil {
		return c, fmt.Errorf("config: timezone: %w", err)
	}
	if c.every, err = time.ParseDuration(env("NUMEROS_EVERY", "1h")); err != nil || c.every < 10*time.Minute {
		return c, errors.New("config: NUMEROS_EVERY must be a duration of at least 10m")
	}
	if c.offset, err = time.ParseDuration(env("NUMEROS_OFFSET", "7m")); err != nil || c.offset < 0 || c.offset >= c.every {
		return c, errors.New("config: NUMEROS_OFFSET must be between 0 and NUMEROS_EVERY")
	}
	return c, nil
}

func main() {
	healthcheck := flag.Bool("healthcheck", false, "probe the local server and exit")
	flag.Parse()
	if *healthcheck {
		port := env("NUMEROS_LISTEN", ":8080")
		if i := strings.LastIndex(port, ":"); i >= 0 {
			port = port[i:]
		}
		client := &http.Client{Timeout: 3 * time.Second}
		resp, err := client.Get("http://127.0.0.1" + port + "/healthz")
		if err != nil || resp.StatusCode != http.StatusOK {
			os.Exit(1)
		}
		return
	}
	logkit.Init("numeros", version) // one JSON object per line from here on
	cfg, err := loadConfig()
	if err != nil {
		logkit.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	db, err := openStore(ctx, cfg)
	if err != nil {
		logkit.Fatal(err)
	}
	if err := db.schema(ctx); err != nil {
		logkit.Fatal(err)
	}
	pub, _ := url.Parse(cfg.instance)
	client := &http.Client{Timeout: 30 * time.Second,
		Transport: &internalTransport{public: pub, internal: cfg.internal, next: http.DefaultTransport}}
	col := &collector{cfg: cfg, db: db, client: client, now: time.Now}
	if cfg.adminToken != "" {
		col.admin = &adminAPI{base: cfg.instance, token: cfg.adminToken, client: client}
	}
	if col.backups, err = backupSources(cfg, func(k string) string { return strings.TrimSpace(os.Getenv(k)) }); err != nil {
		logkit.Fatal(err)
	}
	if len(cfg.platform) > 0 {
		if col.kube, err = inCluster(); err != nil {
			logkit.Fatal(fmt.Errorf("NUMEROS_PLATFORM: %w", err))
		}
	}
	col.load()
	srv, err := newServer(cfg, col)
	if err != nil {
		logkit.Fatal(err)
	}
	if cfg.clientID != "" {
		// Visits get their own connection: they never wait on the hourly round.
		visits, err := openStore(ctx, cfg)
		if err != nil {
			logkit.Fatal(err)
		}
		if err := visits.schema(ctx); err != nil {
			logkit.Fatal(err)
		}
		pg, err := openPages(cfg.pagesPath)
		if err != nil {
			logkit.Fatal(fmt.Errorf("NUMEROS_PAGES_FILE: %w", err))
		}
		srv.enableAccounts(pg, newMeCache(meCompute(visits, cfg)), client)
		srv.enableMore(newMeCache(moreCompute(visits, cfg)))
		log.Printf("sign-in on: %d public pages", pg.count())
	}
	go col.run(ctx)

	m := srv.newMetrics()
	hs := &http.Server{Addr: cfg.listen, Handler: m.HTTP(srv.routes()), ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 10 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second}
	log.Printf("numeros %s listening on %s for %s", version, cfg.listen, cfg.instance)
	if err := m.Start(ctx, cfg.metrics.Listen); err != nil {
		logkit.Fatal(err)
	}
	if err := srv.probes.Serve(ctx, hs); err != nil { // returns after the requests in flight end
		logkit.Fatal(err)
	}
}
