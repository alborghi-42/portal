// Command portal serves 42.bombatomica64.dev: an index of my 42 projects (status and
// marks from the intra, the rest from projects.yaml) and an info page per project.
//
// /<project> is the app itself: the portal reverse-proxies it to APP_HOST:<port> (the
// port comes from projects.yaml) and shows the info page instead when the app is down.
package main

import (
	"context"
	_ "embed"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

//go:embed projects.yaml
var embeddedProjects []byte

func main() {
	var intra *Intra
	if uid, secret := os.Getenv("FT_UID"), os.Getenv("FT_SECRET"); uid != "" && secret != "" {
		intra = NewIntra(uid, secret)
	} else {
		log.Print("FT_UID/FT_SECRET unset: serving projects.yaml without intra data")
	}

	catalog, err := NewCatalog(intra, os.Getenv("PROJECTS_URL"), os.Getenv("APP_HOST"), embeddedProjects)
	if err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go catalog.Run(ctx)

	addr := ":" + cmpOr(os.Getenv("PORT"), "8080")
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("listening on %s", addr)
	srv := &http.Server{Handler: newHandler(catalog, os.Getenv("APP_HOST")), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
	if err := serve(ctx, srv, ln); err != nil {
		log.Fatal(err)
	}
}

// serve runs srv on ln until ctx ends, then gives requests in flight 5 seconds to finish.
func serve(ctx context.Context, srv *http.Server, ln net.Listener) error {
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(shutdown)
	}()
	if err := srv.Serve(ln); err != http.ErrServerClosed {
		return err
	}
	// Serve returns as soon as Shutdown starts, not when it is done.
	<-drained
	return nil
}
