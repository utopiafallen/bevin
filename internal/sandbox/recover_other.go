//go:build !windows && !linux

package sandbox

import (
	"context"
)

func RecoverScratch(ctx context.Context, dataDir, handle string) (string, bool, error) {
	return "sandbox scratch recovery is not supported on this platform", false, nil
}
