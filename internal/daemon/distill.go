// Control-op for session git provenance: the distill scan answers every
// record the daemon's store holds, for `harness distill scan --json`
// (SPEC-0007 slice 1).
//
// Governing: SPEC-0007 REQ "Session Git Provenance"; ADR-0037.
//
// @joestump-agent 01/01/2027 - Added with `harness distill scan` (harness#1041).

package daemon

import (
	"context"
	"fmt"
	"time"

	"github.com/stump-wtf/harness/internal/protocol"
	"github.com/stump-wtf/harness/internal/store"
)

// ProvenanceSource is the store's provenance part as the distill_scan op
// reads it. A *store.Store's Provenance() satisfies it; nil reports no
// records, as a daemon started without a store does.
type ProvenanceSource interface {
	Sessions(ctx context.Context) ([]store.Session, error)
}

// opDistillScan answers distill_scan. A store that cannot be read is an
// internal error, never an empty answer: an empty scan reads as "no session
// ever worked anywhere".
func (c *conn) opDistillScan(req protocol.ControlReq) {
	data, err := distillScanData(c.srv.provenance, time.Now())
	if err != nil {
		_ = c.pc.WriteError(req.ID, protocol.ErrInternal, "distill_scan: %v", err)
		return
	}
	c.respond(req, data)
}

// distillScanData projects the store's records onto the wire.
func distillScanData(src ProvenanceSource, now time.Time) (protocol.DistillScanData, error) {
	out := protocol.DistillScanData{GeneratedAt: now.UTC().Format(time.RFC3339), Sessions: []protocol.ProvenanceRecord{}}
	if src == nil {
		return out, nil
	}
	sessions, err := src.Sessions(context.Background())
	if err != nil {
		return out, fmt.Errorf("read provenance: %w", err)
	}
	for _, s := range sessions {
		rec := protocol.ProvenanceRecord{
			Harness:     s.Harness,
			SessionID:   s.Session,
			Adapter:     s.Adapter,
			Workdir:     s.Workdir,
			Origin:      s.Origin,
			FirstSeenAt: s.FirstSeenAt.UTC().Format(time.RFC3339),
			LastSeenAt:  s.LastSeenAt.UTC().Format(time.RFC3339),
			Pairs:       []protocol.ProvenancePair{},
		}
		for _, p := range s.Pairs {
			rec.Pairs = append(rec.Pairs, protocol.ProvenancePair{
				Branch:      p.Branch,
				Head:        p.Head,
				Authored:    p.Authored,
				FirstSeenAt: p.FirstSeenAt.UTC().Format(time.RFC3339),
				LastSeenAt:  p.LastSeenAt.UTC().Format(time.RFC3339),
			})
		}
		out.Sessions = append(out.Sessions, rec)
	}
	return out, nil
}
