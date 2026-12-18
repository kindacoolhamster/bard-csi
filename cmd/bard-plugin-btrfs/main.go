// Command bard-plugin-btrfs serves one node-local Btrfs instance.
package main

import (
	"context"
	"flag"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/kindacoolhamster/bard-csi/internal/btrfsplugin"
	"github.com/kindacoolhamster/bard-csi/pkg/bardplugin"
)

func main() {
	socket := flag.String("socket", "/var/lib/bard/plugins/btrfs.sock", "unix socket to serve on")
	instance := flag.String("instance", "", "BackendCluster instance served by this process")
	root := flag.String("root", "/var/lib/bard-btrfs", "private directory on an existing Btrfs filesystem with quotas enabled")
	flag.Parse()

	b, err := btrfsplugin.New(*instance, *root)
	if err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := bardplugin.Serve(ctx, *socket, b); err != nil {
		log.Fatal(err)
	}
}
