// Package imagecheck verifies container image availability locally.
package imagecheck

import (
	"context"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/client"
)

// Result describes whether a container image is available locally.
type Result struct {
	Image     string
	Available bool
	Error     error
}

// Check inspects the local Docker daemon for each image without pulling.
func Check(ctx context.Context, images []string) []Result {
	cli, err := client.New(client.FromEnv)
	if err != nil {
		results := make([]Result, len(images))
		for i, img := range images {
			results[i] = Result{Image: img, Error: err}
		}
		return results
	}
	defer func() { _ = cli.Close() }()

	return checkImages(images, func(img string) error {
		_, err := cli.ImageInspect(ctx, img)
		return err
	})
}

func checkImages(images []string, inspect func(string) error) []Result {
	results := make([]Result, len(images))
	for i, img := range images {
		inspectErr := inspect(img)
		switch {
		case inspectErr == nil:
			results[i] = Result{Image: img, Available: true}
		case isNotFound(inspectErr):
			results[i] = Result{Image: img, Available: false}
		default:
			results[i] = Result{Image: img, Error: inspectErr}
		}
	}
	return results
}

func isNotFound(err error) bool {
	return errdefs.IsNotFound(err)
}
