package cli

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os/signal"
	"syscall"
	"time"

	"github.com/zencefilefendi/mnemosyne/internal/model"
	"github.com/zencefilefendi/mnemosyne/internal/ui"
)

func (a *App) ui(ctx context.Context, args []string) error {
	f := a.flags("ui")
	addr := f.String("addr", "127.0.0.1:0", "loopback address to listen on (port 0 picks a free port)")
	if err := parse(f, args); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return usage("ui takes no positional arguments")
	}
	host, _, err := net.SplitHostPort(*addr)
	if err != nil {
		return usage("--addr must be host:port")
	}
	if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return fmt.Errorf("refusing to serve recordings on non-loopback address %s: %w", host, model.ErrInvalid)
	}
	root, err := a.root(true)
	if err != nil {
		return err
	}
	s, err := a.open(ctx, false) // fail early on a missing or old database
	if err != nil {
		return err
	}
	s.Close()
	server, err := ui.New(root)
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp", *addr)
	if err != nil {
		return err
	}
	url := fmt.Sprintf("http://%s/?token=%s", listener.Addr(), server.Token())
	fmt.Fprintf(a.out, "Mnemosyne UI (read-only, loopback only): %s\nThe token in the URL is required; it changes on every run. Press Ctrl-C to stop.\n", url)
	httpServer := &http.Server{Handler: server.Handler(), ReadHeaderTimeout: 10 * time.Second}
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		httpServer.Shutdown(shutdown)
	}()
	if err := httpServer.Serve(listener); err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}
