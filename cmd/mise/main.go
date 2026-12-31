// Command mise is a barbecue dashboard for Combustion Inc. thermometers.
//
//	mise [serve]   run the web dashboard (default)
//	mise bridge    read Bluetooth locally and forward readings to a remote mise server
//	mise import    load cooks exported from a mise dashboard (Export button)
//	mise retrain   relearn the model from the cook history (it also happens on its own)
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/mtoconno/mise/internal/cook"
	"github.com/mtoconno/mise/internal/source"
	"github.com/mtoconno/mise/internal/store"
	"github.com/mtoconno/mise/internal/telemetry"
	"github.com/mtoconno/mise/internal/web"
)

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envBool(key string, def bool) bool {
	v, err := strconv.ParseBool(os.Getenv(key))
	if err != nil {
		return def
	}
	return v
}

func envFloat(key string, def float64) float64 {
	v, err := strconv.ParseFloat(os.Getenv(key), 64)
	if err != nil {
		return def
	}
	return v
}

func main() {
	level := slog.LevelInfo
	if strings.EqualFold(os.Getenv("MISE_LOG_LEVEL"), "debug") {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	slog.SetDefault(log)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if len(os.Args) == 1 && doubleClicked() {
		keepRunningWhenClicked()
		if err := runDesktop(ctx, log); err != nil {
			fmt.Printf("\n%s\n", explain(err))
			waitForEnter()
			os.Exit(1)
		}
		return
	}

	cmd := "serve"
	args := os.Args[1:]
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, args = args[0], args[1:]
	}
	var err error
	switch cmd {
	case "serve":
		err = serve(ctx, log, args, func() {})
	case "bridge":
		err = bridge(ctx, log, args)
	case "health":
		err = health()
	case "calibrate":
		err = calibrate(ctx, args)
	case "import":
		err = importCooks(ctx, args, os.Stdout)
	case "retrain":
		err = retrain(ctx, args, os.Stdout, log)
	default:
		err = fmt.Errorf("unknown command %q (want serve, bridge, health, calibrate, import or retrain)", cmd)
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		log.Error("fatal", "err", err)
		os.Exit(1)
	}
}

// serve runs the dashboard until ctx is done. It calls ready once the
// dashboard can be opened.
func serve(ctx context.Context, log *slog.Logger, args []string, ready func()) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	addr := fs.String("addr", env("MISE_ADDR", ":8080"), "listen address (MISE_ADDR)")
	dbPath := fs.String("db", env("MISE_DB", "data/mise.db"), "SQLite database file (MISE_DB)")
	src := fs.String("source", env("MISE_SOURCE", "ble"), "data source: ble, sim or none (MISE_SOURCE)")
	simSpeed := fs.Float64("sim-speed", envFloat("MISE_SIM_SPEED", 60), "simulator speed-up factor (MISE_SIM_SPEED)")
	simProbes := fs.Int("sim-probes", int(envFloat("MISE_SIM_PROBES", 1)), "simulated probes in the meat, 1 or 2 (MISE_SIM_PROBES)")
	bleConnect := fs.Bool("ble-connect", envBool("MISE_BLE_CONNECT", true), "connect to a MeatNet node/Engine for fan data (MISE_BLE_CONNECT)")
	learnSim := fs.Bool("learn-from-sim", envBool("MISE_LEARN_FROM_SIM", false), "let simulated cooks train the model (MISE_LEARN_FROM_SIM)")
	fs.Parse(args)

	st, err := store.Open(ctx, *dbPath)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer st.Close()
	// Deferred in this order so that on any exit the workers are stopped
	// (cancel) and finished (wg.Wait) before the database closes.
	var wg sync.WaitGroup
	defer wg.Wait()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	log.Info("database ready", "path", *dbPath)

	var s source.Source
	switch *src {
	case "ble":
		s = &source.BLE{Connect: *bleConnect, Log: log}
	case "sim":
		s = &source.Sim{Speed: *simSpeed, Probes: *simProbes}
		log.Info("simulator enabled", "speed", *simSpeed, "probes", *simProbes)
	case "none":
		// Readings arrive only via POST /api/ingest.
	default:
		return fmt.Errorf("unknown source %q", *src)
	}

	cfg := cook.Config{Store: st, SourceName: *src, LearnFromSim: *learnSim, Log: log}
	if ca, ok := s.(source.CookAware); ok {
		cfg.CookAware = ca
	}
	if cl, ok := s.(source.Clocked); ok {
		cfg.Clock = cl
	}
	if s == nil && os.Getenv("MISE_INGEST_TOKEN") != "" {
		cfg.SourceName = "bridge"
	}
	m, err := cook.New(ctx, cfg)
	if err != nil {
		return err
	}

	readings := make(chan telemetry.Reading, 256)
	if s != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.Run(ctx, readings); err != nil && ctx.Err() == nil {
				log.Error("source stopped", "source", s.Name(), "err", err)
			}
		}()
	}
	wg.Add(1)
	go func() { defer wg.Done(); m.Run(ctx, readings) }()
	wg.Add(1)
	go func() { defer wg.Done(); keepAwake(ctx, m.Cooking) }()

	ws := &web.Server{M: m, Store: st, IngestToken: os.Getenv("MISE_INGEST_TOKEN"), Log: log}
	handler := ws.Handler()
	if pw := os.Getenv("MISE_PASSWORD"); pw != "" {
		handler = basicAuth(handler, pw)
	}
	// No WriteTimeout: /api/events streams for as long as the page is open.
	srv := &http.Server{
		Addr: *addr, Handler: handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	srv.RegisterOnShutdown(ws.Close) // end event streams so Shutdown needn't wait for them
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(sctx); err != nil {
			log.Warn("shutdown", "err", err)
		}
	}()
	ln, err := net.Listen("tcp", *addr)
	if err == nil {
		log.Info("dashboard listening", "addr", *addr, "url", "http://localhost"+portOf(*addr))
		go ready()
		err = srv.Serve(ln)
	}
	cancel()
	<-shutdownDone // requests under way are finished before the database closes
	if !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func portOf(addr string) string {
	if i := strings.LastIndex(addr, ":"); i >= 0 {
		return addr[i:]
	}
	return ""
}

// basicAuth protects the dashboard when it is exposed beyond localhost.
// Health checks and bridge ingest (which has its own token) are exempt.
func basicAuth(h http.Handler, password string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" || r.URL.Path == "/api/ingest" {
			h.ServeHTTP(w, r)
			return
		}
		// Compare fixed-length hashes so timing doesn't reveal the length.
		_, pw, ok := r.BasicAuth()
		got, want := sha256.Sum256([]byte(pw)), sha256.Sum256([]byte(password))
		if !ok || subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
			w.Header().Set("WWW-Authenticate", `Basic realm="mise"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		h.ServeHTTP(w, r)
	})
}

// health checks a running server; used as the container health check
// (the runtime image has no shell or curl).
func health() error {
	c := &http.Client{Timeout: 3 * time.Second}
	resp, err := c.Get("http://127.0.0.1" + portOf(env("MISE_ADDR", ":8080")) + "/healthz")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 16))
	if resp.StatusCode != http.StatusOK || string(body) != "ok" { // or another program has the port
		return fmt.Errorf("health: %s", resp.Status)
	}
	return nil
}

// rejectedForGood reports whether the server will never accept a batch it
// answered with this status (so resending it is pointless). Rate limits and
// timeouts are worth retrying; so are server errors.
func rejectedForGood(code int) bool {
	return code >= 400 && code < 500 && code != http.StatusTooManyRequests && code != http.StatusRequestTimeout
}

// bridge reads Bluetooth on this machine and forwards readings to a remote
// mise server, for when the server runs somewhere without Bluetooth.
func bridge(ctx context.Context, log *slog.Logger, args []string) error {
	fs := flag.NewFlagSet("bridge", flag.ExitOnError)
	server := fs.String("server", env("MISE_SERVER", ""), "base URL of the mise server, e.g. https://bbq.example.com (MISE_SERVER)")
	token := fs.String("token", env("MISE_INGEST_TOKEN", ""), "ingest token matching the server's MISE_INGEST_TOKEN")
	bleConnect := fs.Bool("ble-connect", envBool("MISE_BLE_CONNECT", true), "connect to a MeatNet node/Engine for fan data")
	fs.Parse(args)
	if *server == "" || *token == "" {
		return errors.New("bridge needs -server and -token")
	}
	url := strings.TrimRight(*server, "/") + "/api/ingest"

	readings := make(chan telemetry.Reading, 1024)
	b := &source.BLE{Connect: *bleConnect, Log: log}
	var wg sync.WaitGroup
	defer wg.Wait() // let the Bluetooth scan stop
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := b.Run(ctx, readings); err != nil {
			log.Error("bluetooth stopped", "err", err)
		}
	}()

	client := &http.Client{Timeout: 10 * time.Second}
	var batch []telemetry.Reading
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	log.Info("bridge forwarding", "to", url)
	for {
		select {
		case <-ctx.Done():
			return nil
		case r := <-readings:
			batch = append(batch, r)
			if len(batch) > 2000 { // server unreachable for a long time: keep the newest
				batch = batch[len(batch)-2000:]
			}
		case <-tick.C:
			if len(batch) == 0 {
				continue
			}
			body, _ := json.Marshal(batch)
			req, _ := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+*token)
			resp, err := client.Do(req)
			if err != nil {
				log.Warn("forward failed; will retry", "err", err, "queued", len(batch))
				continue
			}
			msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
			resp.Body.Close()
			switch code := resp.StatusCode; {
			case code < 300:
			case rejectedForGood(code):
				// The server will never accept this batch (bad token, bad or
				// skewed readings): drop it rather than resend it forever.
				log.Warn("server rejected readings; dropping batch", "status", resp.Status, "dropped", len(batch), "error", strings.TrimSpace(string(msg)))
				batch = batch[:0]
				continue
			default:
				log.Warn("server error; will retry", "status", resp.Status, "queued", len(batch))
				continue
			}
			batch = batch[:0]
		}
	}
}
