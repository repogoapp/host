// Command push is RepoGo's push service, push.repogo.app: a host sends each
// notification as one signed request, and this hands it to Apple or Google
// with the keys only it holds. What a push says is sealed for the phone, so
// it is unreadable here. Hosts up to 0.1.60 push through the relay instead.
package main

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/repogoapp/host/internal/pushgate"
	"github.com/repogoapp/host/internal/pushservice"
)

func main() {
	log := slog.New(slog.NewTextHandler(os.Stdout, nil))
	if err := run(log); err != nil {
		log.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	gate, err := pushgate.FromEnv(log)
	if err != nil {
		return err
	}
	if gate == nil {
		return errors.New("no APNs or FCM key")
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(http.ResponseWriter, *http.Request) {})
	mux.Handle("POST "+pushservice.Path, &pushservice.Server{
		Name: cmp.Or(os.Getenv("PUSH_NAME"), "push.repogo.app"), Gate: gate, Address: address, Log: log,
	})
	srv := &http.Server{
		Addr: cmp.Or(os.Getenv("PUSH_ADDR"), ":8080"), Handler: mux,
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 20 * time.Second,
		MaxHeaderBytes: 16 << 10,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		<-ctx.Done()
		// Pushes already taken finish before a deploy replaces this.
		wait, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = srv.Shutdown(wait)
	}()
	log.Info("push service listening", "addr", srv.Addr)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	<-stopped
	return nil
}

// address is the caller's: Fly's proxy names it, overwriting any the caller sent.
func address(r *http.Request) string {
	if ip := r.Header.Get("Fly-Client-IP"); ip != "" {
		return ip
	}
	ip, _, _ := net.SplitHostPort(r.RemoteAddr)
	return ip
}
