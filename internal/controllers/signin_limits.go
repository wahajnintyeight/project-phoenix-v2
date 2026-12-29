package controllers

import (
	"net/http"
	"net/mail"
	"strings"
	"sync"
	"time"
)

const (
	leastPassword = 8
	// bcrypt reads no further than this.
	mostPassword = 72
)

// Slows down guessing. Counts start again every minute and live in memory.
var signInLimit = struct {
	sync.Mutex
	minute int64
	counts map[string]int
}{}

func allowSignIn(key string, most int) bool {
	signInLimit.Lock()
	defer signInLimit.Unlock()
	if m := time.Now().Unix() / 60; signInLimit.counts == nil || m != signInLimit.minute {
		signInLimit.minute, signInLimit.counts = m, map[string]int{}
	}
	signInLimit.counts[key]++
	return signInLimit.counts[key] <= most
}

// The address our own proxy saw. Callers can write the earlier ones themselves.
func proxiedIP(r *http.Request) string {
	hops := strings.Split(r.Header.Get("X-Forwarded-For"), ",")
	if ip := strings.TrimSpace(hops[len(hops)-1]); ip != "" {
		return ip
	}
	return GetClientIP(r)
}

func validEmail(s string) bool {
	a, err := mail.ParseAddress(s)
	return err == nil && a.Address == s && len(s) <= 254
}
