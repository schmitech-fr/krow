package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func envBool(key string) bool {
	v := os.Getenv(key)
	return v == "1" || v == "true" || v == "yes"
}

func envInt(key string, fallback int) int {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	var n int
	if _, err := fmt.Sscanf(v, "%d", &n); err != nil || n <= 0 {
		return fallback
	}
	return n
}

// envInt64 reads a numeric setting from the environment.
//
// A value that will not parse is a hard failure rather than a silent fallback: KROW_MAX_ACTIVE_DEADLINE=1h
// is somebody asking for a ceiling and getting none, which is the opposite of what they asked for and
// invisible until a job runs for a week.
func envInt64(key string, fallback int64) int64 {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		panic(fmt.Sprintf("%s=%q is not a number of seconds", key, raw))
	}
	return n
}
