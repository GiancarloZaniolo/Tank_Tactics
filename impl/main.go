package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"tanktactics/internal/securestore"
)

func main() {
	listen := flag.String("listen", "127.0.0.1:8080", "HTTP listen address; use a TLS reverse proxy for remote play")
	dataDir := flag.String("data", "data", "private encrypted data directory")
	keyPath := flag.String("key-file", "", "local master key path (default: data directory/master.key)")
	secure := flag.Bool("secure-cookies", false, "require HTTPS for session cookies; enable behind a TLS proxy")
	debug := flag.Bool("debug-next-day", false, "enable the host's next-day control for local testing only")
	flag.Parse()
	if *debug {
		host, _, err := net.SplitHostPort(*listen)
		if err != nil || !net.ParseIP(host).IsLoopback() || *secure {
			log.Fatal("-debug-next-day requires a numeric loopback listen address and development HTTP mode")
		}
	}
	if err := os.MkdirAll(*dataDir, 0700); err != nil {
		log.Fatal(err)
	}
	info, err := os.Lstat(*dataDir)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		log.Fatal("data directory must be a real private directory (0700)")
	}
	lock, err := os.OpenFile(filepath.Join(*dataDir, "server.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		log.Fatal(err)
	}
	defer lock.Close()
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		log.Fatal("data directory already used by another server")
	}
	if *keyPath == "" {
		*keyPath = filepath.Join(*dataDir, "master.key")
	}
	statePath := filepath.Join(*dataDir, "state.enc.json")
	if _, err := os.Stat(statePath); err == nil {
		if _, err := os.Lstat(*keyPath); errors.Is(err, os.ErrNotExist) {
			log.Fatal("existing state has no key; restore the original key, do not generate a replacement")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		log.Fatal(err)
	}
	wrapper, err := securestore.NewLocalKeyWrapper(*keyPath)
	if err != nil {
		log.Fatal(err)
	}
	app, err := newApp(securestore.New(statePath, wrapper), *secure)
	if err != nil {
		log.Fatal("cannot load encrypted game state: ", err)
	}
	if err := app.initAvatars(filepath.Join(*dataDir, "avatars")); err != nil {
		log.Fatal("cannot initialize avatar storage: ", err)
	}
	app.debugNextDay = *debug
	srv := &http.Server{Addr: *listen, Handler: app.handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 20 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				app.mu.Lock()
				err := app.tick()
				app.mu.Unlock()
				if err != nil {
					log.Print("encrypted storage unavailable; restart after fixing storage")
				}
			}
		}
	}()
	go func() {
		<-ctx.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}()
	log.Printf("Tank Tactics listening on %s (local-file envelope encryption; server knows game secrets)", *listen)
	if !*secure {
		log.Print("development HTTP mode: use TLS and -secure-cookies before remote play")
	}
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}
