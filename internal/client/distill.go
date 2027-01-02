package client

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/stump-wtf/harness/internal/protocol"
)

// DistillScan asks the daemon for every recorded session git provenance
// record, which `harness distill scan` prints (SPEC-0007 REQ "Session Git
// Provenance").
//
// A daemon older than ProtoMinor 33 does not know the op. It answers
// unknown_op, which on its own reads like a typo in the client; the error
// says what it actually means.
func (c *Client) DistillScan() (protocol.DistillScanData, error) {
	resp, err := c.call(protocol.ControlReq{Op: protocol.OpDistillScan})
	if err != nil {
		var em *protocol.ErrorMsg
		if errors.As(err, &em) && em.Code == protocol.ErrUnknownOp {
			return protocol.DistillScanData{}, fmt.Errorf("client: daemon proto %q predates `harness distill` (needs 1.%d); restart the daemon on this version",
				c.daemon.ProtoVersion, distillMinor)
		}
		return protocol.DistillScanData{}, err
	}
	var out protocol.DistillScanData
	return out, json.Unmarshal(resp.Data, &out)
}

// distillMinor is the ProtoMinor that added the distill_scan op.
const distillMinor = 33
