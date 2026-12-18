// Command bard-plugin-sharedfs serves one shared POSIX filesystem instance.
package main

import (
	"context"
	"flag"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/kindacoolhamster/bard-csi/internal/sharedfsplugin"
	"github.com/kindacoolhamster/bard-csi/pkg/bardplugin"
)

func main() {
	socket := flag.String("socket", "/var/lib/bard/plugins/sharedfs.sock", "unix socket to serve on")
	root := flag.String("root", "/var/lib/bard-sharedfs", "private directory on the existing shared filesystem")
	instance := flag.String("instance", "", "BackendCluster instance served by this process (required DNS label)")
	flag.Parse()

	b, err := sharedfsplugin.New(*instance, *root)
	if err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := bardplugin.Serve(ctx, *socket, b); err != nil {
		log.Fatal(err)
	}
}
