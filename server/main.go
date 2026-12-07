package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/kdlbs/kandev/pluginsdk"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	plugin := &hindsightPlugin{ctx: ctx, wake: make(chan struct{}, 1)}
	pluginsdk.Serve(plugin)
}
