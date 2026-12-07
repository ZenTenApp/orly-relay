package policy

import (
	"fmt"
	"strings"
	"sync/atomic"

	"git.smesh.lol/orly/pkg/lol/log"
)

// RetentionForever exempts a kind from a global retention limit.
const RetentionForever = "forever"

// Retention is a parsed snapshot of the per-kind "retention" settings.
// Values are in seconds; 0 means keep forever.
type Retention struct {
	global int64
	kinds  map[uint16]int64
}

// Cutoff returns the unix timestamp before which events of kind are past
// retention, or 0 when the kind is kept forever.
func (r *Retention) Cutoff(kind uint16, now int64) int64 {
	if r == nil {
		return 0
	}
	sec, ok := r.kinds[kind]
	if !ok {
		sec = r.global
	}
	if sec <= 0 {
		return 0
	}
	return now - sec
}

// parseRetention parses a retention value: "forever" or a positive ISO-8601
// duration. It returns seconds, 0 for forever.
func parseRetention(s string) (int64, error) {
	if strings.TrimSpace(s) == RetentionForever {
		return 0, nil
	}
	sec, err := parseDuration(s)
	if err != nil {
		return 0, err
	}
	if sec <= 0 {
		return 0, fmt.Errorf("retention %q must be positive (use %q to keep forever)", s, RetentionForever)
	}
	return sec, nil
}

func validateRetention(s, where string) error {
	if s == "" {
		return nil
	}
	if _, err := parseRetention(s); err != nil {
		return fmt.Errorf("invalid retention %q in %s: %v (use an ISO-8601 duration like \"P30D\", or %q)", s, where, err, RetentionForever)
	}
	return nil
}

// retentionPtr holds the snapshot outside P so hot reload can swap it atomically.
type retentionPtr = atomic.Pointer[Retention]

// buildRetention rebuilds the retention snapshot from the current rules.
// Invalid values are logged and treated as unset, never as "delete".
func (p *P) buildRetention() {
	r := &Retention{kinds: make(map[uint16]int64)}
	set := false
	if s := p.Global.Retention; s != "" {
		if sec, err := parseRetention(s); err != nil {
			log.W.F("policy: ignoring global retention: %v", err)
		} else {
			r.global = sec
			set = true
		}
	}
	for kind, rule := range p.rules {
		if rule.Retention == "" {
			continue
		}
		sec, err := parseRetention(rule.Retention)
		if err != nil {
			log.W.F("policy: ignoring retention for kind %d: %v", kind, err)
			continue
		}
		r.kinds[uint16(kind)] = sec
		set = true
	}
	if !set {
		p.retention.Store(nil)
		return
	}
	p.retention.Store(r)
	log.I.F("policy: retention global=%ds, %d kind override(s)", r.global, len(r.kinds))
}

// RetentionSnapshot returns the current retention settings, or nil when no
// retention is configured. Safe for concurrent use.
func (p *P) RetentionSnapshot() *Retention {
	if p == nil {
		return nil
	}
	return p.retention.Load()
}

// retentionShorter reports whether next keeps events for less time than cur.
// Unset and "forever" both mean unlimited; unparseable values count as unset.
func retentionShorter(next, cur string) bool {
	n, _ := parseRetention(orForever(next))
	c, _ := parseRetention(orForever(cur))
	return n > 0 && (c == 0 || n < c)
}

func orForever(s string) string { return orDefault(s, RetentionForever) }

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}
