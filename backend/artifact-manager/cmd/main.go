package main

import (
	"os"

	"k8s.io/klog/v2"

	"artifact-manager/cmd/app"
	"artifact-manager/pkg/diagnostics"
)

func main() {
	if err := app.NewServerCommand().Execute(); err != nil {
		diagnostics.LogError(err, "Artifact Manager stopped")
		klog.Flush()
		os.Exit(1)
	}
	klog.Flush()
}
