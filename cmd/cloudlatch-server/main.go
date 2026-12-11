package main

import (
	"context"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/lhc44/CloudLatch/internal/server"
	"github.com/lhc44/CloudLatch/internal/store"
)

func main() {
	listen := flag.String("listen", "127.0.0.1:8790", "HTTP listen address")
	dataDir := flag.String("data", "./data", "persistent data directory")
	authMode := flag.String("auth", "standalone", "auth mode: standalone or proxy")
	adbBin := flag.String("adb", "", "path to adb binary (default: search PATH)")
	adbPort := flag.Int("adb-port", 15037, "isolated loopback ADB server port")
	scrcpyJar := flag.String("scrcpy-jar", "", "path to scrcpy-server v4.0 jar")
	publicURL := flag.String("public-url", "", "default public HTTPS URL (e.g. https://phone.spacesi.dpdns.org)")
	flag.Parse()

	absData, err := filepath.Abs(*dataDir)
	if err != nil {
		log.Fatalf("resolve data dir: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(absData, "downloads"), 0o755); err != nil {
		log.Fatalf("mkdir data dir: %v", err)
	}

	jar := *scrcpyJar
	if jar == "" {
		jar = filepath.Join(absData, "scrcpy-server-v4.0")
	}

	st, err := store.Open(filepath.Join(absData, "state.json"))
	if err != nil {
		log.Fatalf("open store: %v", err)
	}
	if *publicURL != "" && st.Settings().PublicURL == "" {
		_ = st.UpdateSettings(func(cfg *store.Settings) { cfg.PublicURL = *publicURL })
	}

	srv := server.New(st, *authMode, absData, *adbBin, *adbPort, jar)
	httpSrv := &http.Server{
		Addr:              *listen,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 15 * time.Second,
	}

	go func() {
		log.Printf("CloudLatch server listening on http://%s (auth=%s, data=%s)", *listen, *authMode, absData)
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("listen failed: %v", err)
		}
	}()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	<-sig
	log.Println("shutting down CloudLatch server...")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(ctx)
}
