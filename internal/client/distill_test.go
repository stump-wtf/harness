package client

// `harness distill scan` — Tests
//
// The verb's success against a real daemon is cmd/harness's to check. What
// only this package can see is the client's one decision of its own: a daemon
// from before ProtoMinor 33 answers distill_scan with unknown_op, and the
// error the operator reads must say what that is rather than quote the wire.
//
// Governing: SPEC-0007 REQ "Session Git Provenance"; stump.wtf/harness#1041.
//
// @joestump-agent 01/01/2027 - Added with `harness distill scan` (harness#1041).

import (
	"encoding/json"
	"net"
	"strings"
	"testing"

	"github.com/stump-wtf/harness/internal/protocol"
)

// fakeDaemon is a stand-in daemon on a short socket: it answers the client's
// HELLO with proto, then hands every control request to reply, which writes
// the daemon's answer itself. It serves the one client that dials it.
func fakeDaemon(t *testing.T, proto string, reply func(pc *protocol.Conn, req protocol.ControlReq)) string {
	t.Helper()
	socket := shortSocket(t, "fake.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		pc := protocol.NewConn(conn)
		if _, err := pc.ReadFrame(); err != nil { // the client's HELLO
			return
		}
		if err := pc.WriteJSON(protocol.TypeHello, &protocol.Hello{ProtoVersion: proto, DaemonVersion: "test"}); err != nil {
			return
		}
		for {
			f, err := pc.ReadFrame()
			if err != nil {
				return
			}
			var req protocol.ControlReq
			if f.Type != protocol.TypeControlReq || json.Unmarshal(f.Payload, &req) != nil {
				return
			}
			reply(pc, req)
		}
	}()
	return socket
}

// TestDistillScanNamesADaemonThatPredatesTheVerb: unknown_op on its own
// reads like a typo in the client. The error must say the daemon is older
// than the verb, and which proto it needs.
func TestDistillScanNamesADaemonThatPredatesTheVerb(t *testing.T) {
	socket := fakeDaemon(t, "1.32", func(pc *protocol.Conn, req protocol.ControlReq) {
		_ = pc.WriteError(req.ID, protocol.ErrUnknownOp, "unknown op %q", req.Op)
	})
	c, err := Dial(socket, "test-client", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_, err = c.DistillScan()
	if err == nil || !strings.Contains(err.Error(), "daemon proto \"1.32\" predates `harness distill` (needs 1.33)") {
		t.Errorf("DistillScan against a 1.32 daemon: err = %v, want it named", err)
	}
}

// TestDistillScanSendsTheOpAndDecodesTheReply: the request carries nothing
// but the op, and the reply comes back as the records the daemon sent.
func TestDistillScanSendsTheOpAndDecodesTheReply(t *testing.T) {
	socket := fakeDaemon(t, protocol.ProtoVersion, func(pc *protocol.Conn, req protocol.ControlReq) {
		if req.Op != protocol.OpDistillScan || req.Name != "" || len(req.Names) != 0 {
			t.Errorf("request = %+v, want a bare distill_scan", req)
		}
		_ = pc.WriteJSON(protocol.TypeControlResp, &protocol.ControlResp{ID: req.ID, Op: req.Op, Data: []byte(`{
			"generated_at": "2027-01-01T12:00:00Z",
			"sessions": [{"harness": "coder", "session_id": "live", "adapter": "crush", "workdir": "/w",
				"origin": "https://gitea.example/stump.wtf/harness.git",
				"first_seen_at": "2027-01-01T12:00:00Z", "last_seen_at": "2027-01-01T12:00:05Z",
				"pairs": [{"branch": "main", "head": "` + strings.Repeat("a", 40) + `", "authored": false,
					"first_seen_at": "2027-01-01T12:00:00Z", "last_seen_at": "2027-01-01T12:00:05Z"}]}]
		}`)})
	})
	c, err := Dial(socket, "test-client", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	data, err := c.DistillScan()
	if err != nil {
		t.Fatal(err)
	}
	if data.GeneratedAt != "2027-01-01T12:00:00Z" || len(data.Sessions) != 1 {
		t.Fatalf("reply = %+v", data)
	}
	r := data.Sessions[0]
	if r.Harness != "coder" || r.SessionID != "live" || r.Adapter != "crush" || r.Workdir != "/w" || r.Origin != "https://gitea.example/stump.wtf/harness.git" {
		t.Errorf("record = %+v", r)
	}
	if r.FirstSeenAt != "2027-01-01T12:00:00Z" || r.LastSeenAt != "2027-01-01T12:00:05Z" {
		t.Errorf("record times = %q .. %q", r.FirstSeenAt, r.LastSeenAt)
	}
	if len(r.Pairs) != 1 || r.Pairs[0].Branch != "main" || r.Pairs[0].Head != strings.Repeat("a", 40) || r.Pairs[0].Authored {
		t.Errorf("pairs = %+v", r.Pairs)
	}
}
