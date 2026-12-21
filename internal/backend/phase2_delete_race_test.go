//go:build race

package backend

import "time"

func phase2PerfLimit(base time.Duration) time.Duration {
	return base * 8
}
