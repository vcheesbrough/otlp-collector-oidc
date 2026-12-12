package oidcclientauth

import (
	"sync"

	"go.uber.org/zap"
)

// skipReason is why a JWKS read ignored a key. Its String is the reason field
// of the warning, so it is a closed set: a new reason is a new constant, and
// the exhaustive linter fails every switch that misses it.
type skipReason int

const (
	// skipUnparseable: go-jose cannot parse the key, an RSA key over 4096
	// bits or a key type it does not know among them.
	skipUnparseable skipReason = iota
	// skipNotPublic: the key carries private or symmetric material.
	skipNotPublic
	// skipEncryption: the key is marked "use": "enc".
	skipEncryption
)

func (s skipReason) String() string {
	switch s {
	case skipUnparseable:
		return "unparseable"
	case skipNotPublic:
		return "not_public"
	case skipEncryption:
		return "encryption"
	default:
		return "unknown"
	}
}

// skippedKey is one key a JWKS read ignored. It is comparable, so a read's
// skips can be told apart from the previous read's.
type skippedKey struct {
	// kid is the key's kid as the JWKS states it, possibly empty.
	kid    string
	reason skipReason
	// detail is go-jose's error for an unparseable key, empty otherwise.
	detail string
}

// skipLog warns once about each key a JWKS read ignores, when a read first
// finds it, so a provider that always publishes such a key does not write a
// line per scheduled re-read. A key that leaves the JWKS and comes back is
// warned about again. It remembers only the latest read's skips, so it is
// bounded by the JWKS size limit.
type skipLog struct {
	logger *zap.Logger
	issuer string

	mu sync.Mutex // guards last
	// last is the skips of the latest read that decoded.
	last map[skippedKey]struct{}
}

var _ skipObserver = (*skipLog)(nil)

func newSkipLog(logger *zap.Logger, issuer string) *skipLog {
	return &skipLog{logger: logger, issuer: issuer, last: map[skippedKey]struct{}{}}
}

// observe warns about every key in skipped the previous read did not skip,
// and remembers skipped as the latest read's.
func (s *skipLog) observe(skipped []skippedKey) {
	current := make(map[skippedKey]struct{}, len(skipped))
	for _, k := range skipped {
		current[k] = struct{}{}
	}
	s.mu.Lock()
	previous := s.last
	s.last = current
	s.mu.Unlock()
	// In JWKS order, each key once even if the JWKS repeats it.
	warned := map[skippedKey]struct{}{}
	for _, k := range skipped {
		if _, seen := previous[k]; seen {
			continue
		}
		if _, done := warned[k]; done {
			continue
		}
		warned[k] = struct{}{}
		fields := []zap.Field{
			zap.String("issuer", s.issuer),
			zap.String("kid", k.kid),
			zap.String("reason", k.reason.String()),
		}
		if k.detail != "" {
			fields = append(fields, zap.String("error", k.detail))
		}
		s.logger.Warn("Ignoring a JWKS key; tokens signed with it are refused unknown kid", fields...)
	}
}
