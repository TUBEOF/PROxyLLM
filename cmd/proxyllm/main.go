// Command proxyllm runs the PROxyLLM LLM proxy server: it parses the layered
// configuration, initializes storage, wires the HTTP mux, the provider
// stack, and the admin WebUI, and serves the API surfaces.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/tubeof/proxyllm/internal/config"
	"github.com/tubeof/proxyllm/internal/observability"
	"github.com/tubeof/proxyllm/internal/server"
	"github.com/tubeof/proxyllm/internal/storage"
	"github.com/tubeof/proxyllm/internal/tools/firecrawl"
)

// loadMasterKey resolves the envelope master key per the documented order:
// PROXYLLM_MASTER_KEY ENV, then keyfile.
func loadMasterKey(cfg *config.Config) ([]byte, bool, error) {
	envVal, envSet := config.MasterKeyFromEnv()
	return storage.LoadMasterKey(envVal, envSet, cfg.Storage.MasterKeyPath)
}

// serverOptions assembles the server wiring options from config. The
// web-tool emulator activates only when a Firecrawl API key is
// configured: without one there is nothing to emulate with, and the
// emulation loop then degrades to the documented "unavailable" error
// results. Never silently off — the caller logs the state.
func serverOptions(cfg *config.Config, masterKey []byte) []server.Option {
	opts := []server.Option{
		// Mount the admin API: the master key doubles as the
		// session/CSRF HMAC secret — the same bytes that sealed the
		// storage envelope, so WebUI sessions and at-rest secrets break
		// and rotate together.
		server.WithMasterKey(masterKey),
	}
	if apiKey, ok := config.FirecrawlAPIKeyFromEnv(); ok && apiKey != "" {
		opts = append(opts, server.WithEmulator(
			firecrawl.NewEmulator(cfg.Firecrawl.BaseURL, apiKey, nil)))
	}
	return opts
}

func main() {
	// `-healthcheck` is the container healthcheck entry: probe the
	// server's /healthz and exit 0/1. Kept in-binary so the distroless
	// image (no curl/wget) can healthcheck without extra tooling.
	if len(os.Args) > 1 && os.Args[1] == "-healthcheck" {
		os.Exit(healthcheck(os.Getenv("PROXYLLM_HEALTHCHECK_ADDR")))
	}
	// Install the redacting handler on the DEFAULT logger before run() so
	// fatal errors from early startup (config load, logger init, storage
	// open, master key resolution) cannot bypass redaction — ADR-007
	// control 3: no log call site reaches stderr unredacted. Level/format
	// configuration is re-applied inside run().
	slog.SetDefault(slog.New(observability.NewRedactingHandler(
		slog.NewJSONHandler(os.Stdout, nil), observability.NewRedactor())))
	if err := run(); err != nil {
		slog.Default().Error("fatal", "error", err)
		os.Exit(1)
	}
}

// healthcheck performs an HTTP GET against /healthz. The target address
// is PROXYLLM_HEALTHCHECK_ADDR if set, else the server bind
// PROXYLLM_SERVER_ADDR, else the default :8080. All output is redacted
// like every other log call site (ADR-007 control 3).
func healthcheck(addr string) int {
	red := observability.NewRedactor()
	if addr == "" {
		addr = os.Getenv("PROXYLLM_SERVER_ADDR")
	}
	if addr == "" {
		addr = "localhost:8080"
	}
	if strings.HasPrefix(addr, ":") {
		addr = "localhost" + addr
	}
	client := &http.Client{Timeout: 3 * time.Second}
	// addr is operator-controlled (ENV or localhost default), never
	// request-derived input — no SSRF taint in practice.
	resp, err := client.Get("http://" + addr + "/healthz") //nolint:gosec // operator-controlled address
	if err != nil {
		fmt.Fprintln(os.Stderr, red.Redact("healthcheck failed: "+err.Error()))
		return 1
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintf(os.Stderr, "healthcheck failed: status %d\n", resp.StatusCode)
		return 1
	}
	return 0
}

func run() error {
	// Config: defaults -> file -> ENV -> DB (highest).
	cfg, err := config.Load()
	if err != nil {
		return err
	}

	logger, err := observability.NewLogger(cfg.Log)
	if err != nil {
		return err
	}
	slog.SetDefault(logger)

	// No auth-disabled warning here: server.New emits the canonical loud
	// one-time startup warning when cfg.Auth.Disabled is set (ADR-007
	// control 1 — the wiring layer owns it, so there is exactly one).

	store, err := storage.Open(cfg.Storage)
	if err != nil {
		return err
	}
	defer func() {
		if err := store.Close(); err != nil {
			logger.Warn("store close", "error", err)
		}
	}()

	// Resolve the envelope master key (ENV PROXYLLM_MASTER_KEY over
	// keyfile; generated 0600 on first start) and attach the envelope to
	// the store so secret columns are encrypted at rest.
	masterKey, generated, err := loadMasterKey(cfg)
	if err != nil {
		return err
	}
	// A GENERATED key in front of an existing database means every stored
	// credential and client key is unreadable — say so loudly instead of
	// letting the operator discover it per request.
	if generated {
		hasKeys := false
		if n, qerr := store.CountProviderTokens(context.Background()); qerr == nil {
			hasKeys = n > 0
		}
		if !hasKeys {
			if rows, qerr := store.ListClientKeys(context.Background()); qerr == nil {
				hasKeys = len(rows) > 0
			}
		}
		if hasKeys {
			logger.Error("master key regenerated WITHOUT the stored secrets being reachable — "+
				"the key file was missing while the database already holds sealed credentials; "+
				"provider tokens and client keys from before do not decrypt. Restore the previous "+
				"key file (PROXYLLM_MASTER_KEY works too), delete the stale credentials in the "+
				"console, or reset the database.",
				"data_dir", cfg.Storage.DataDir)
		}
	}
	envelope, err := storage.NewEnvelope(masterKey)
	if err != nil {
		return err
	}
	store.SetEnvelope(envelope)
	// Client keys hash under the same master key (keyhash.go): a keyed MAC
	// instead of Argon2id, because a 256-bit random secret has nothing to
	// brute-force and the KDF cost was paid on every request. Set together with
	// the envelope — a store with neither is a store that cannot create keys.
	store.SetKeyHasher(storage.NewKeyHasher(masterKey))

	// The no-web-tool-backend warning lives in server.New, after the stored
	// provider rows load: an ENV-only check here cannot see a WebUI-configured
	// account and would tell the operator the opposite of the truth.
	srv, err := server.New(cfg, store, logger, append(serverOptions(cfg, masterKey), server.WithModelSync())...)
	if err != nil {
		return err
	}

	// Timeout policy: a streaming proxy must
	// NOT set ReadTimeout/WriteTimeout — they are absolute per-connection
	// deadlines that kill legitimate long SSE streams (no per-Write
	// deadline access from ServeHTTP). Stream liveness is enforced by the
	// executor's relayed-bytes watchdog, not the server socket. What
	// the server does set: the Slowloris guard on headers and the
	// keep-alive idle bound.
	httpSrv := &http.Server{
		Addr:              cfg.Server.Addr,
		Handler:           srv,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	// Serve until interrupted, then shut down gracefully.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		logger.Info("listening", "addr", httpSrv.Addr)
		errCh <- httpSrv.ListenAndServe()
	}()

	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-ctx.Done():
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return httpSrv.Shutdown(shutdownCtx)
}
