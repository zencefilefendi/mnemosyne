package cli

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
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

// dashboard writes a self-contained HTML snapshot of the project dashboard.
func (a *App) dashboard(ctx context.Context, args []string) error {
	f := a.flags("dashboard")
	output := f.String("output", "", "new HTML file to write (created 0600, never overwritten)")
	days := f.Int("days", 0, "trailing window in days (0: all time)")
	harness := f.String("harness", "", "only this harness")
	if err := parse(f, args); err != nil {
		return err
	}
	if f.NArg() != 0 || *output == "" || *days < 0 || *days > 3650 {
		return usage("dashboard --output FILE [--days N] [--harness NAME]")
	}
	root, err := a.root(true)
	if err != nil {
		return err
	}
	page, err := ui.StaticDashboard(ctx, root, *days, *harness, a.version)
	if err != nil {
		return err
	}
	file, err := os.OpenFile(*output, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if _, err := file.Write(page); err != nil {
		file.Close()
		os.Remove(*output)
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return a.print(map[string]any{"output": *output, "bytes": len(page)}, fmt.Sprintf("Wrote %s (%d bytes). It contains recorded project data (error texts, hosts, costs); share it as you would the database. It makes no network requests.\n", terminalText(*output, false), len(page)))
}
