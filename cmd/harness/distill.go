package main

// Distill Verb
//
// `harness distill scan`: every session git provenance record the daemon
// kept — for each working directory a harvested session reported, the origin
// remote URL with its credentials stripped, and every (branch, HEAD) pair the
// directory showed, a pair marked authored only when its HEAD first appeared
// during the session. `--json` is the whole reply, the input of the distill
// pipeline's linking step (SPEC-0007 design, slice 1); the table is what a
// person scans. Neither carries a credential: the origin was stripped before
// the daemon stored it.
//
// Governing: SPEC-0007 REQ "Session Git Provenance"; ADR-0002 (the CLI is the
// supported programmatic surface, so --json is a contract).
//
// @joestump-agent 01/01/2027 - Introduced for stump.wtf/harness#1041.

import (
	"fmt"
	"io"
	"os"

	"github.com/spf13/cobra"

	"github.com/stump-wtf/harness/internal/client"
	"github.com/stump-wtf/harness/internal/protocol"
)

func newDistillCmd(g *globalOpts) *cobra.Command {
	cmd := &cobra.Command{
		Use:           "distill",
		Short:         "skill distillation inputs from the daemon's records",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	scan := &cobra.Command{
		Use:           "scan",
		Short:         "print every session git provenance record",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return run("distill scan", g.opts())
		},
	}
	cmd.AddCommand(scan)
	return cmd
}

// cmdDistillScan prints the provenance records: one row per (branch, HEAD)
// pair, and one row for a directory that showed none.
func cmdDistillScan(c *client.Client, o verbOpts) error {
	data, err := c.DistillScan()
	if err != nil {
		return err
	}
	if o.json {
		return printJSON(data)
	}
	return printProvenanceTable(os.Stdout, data)
}

func printProvenanceTable(w io.Writer, data protocol.DistillScanData) error {
	if len(data.Sessions) == 0 {
		_, err := fmt.Fprintln(w, "no provenance records (sessions of a harness with harvest_trajectory = true appear here)")
		return err
	}
	t := NewTable(w, "HARNESS", "SESSION", "WORKDIR", "BRANCH", "HEAD", "AUTHORED", "ORIGIN")
	for _, r := range data.Sessions {
		if len(r.Pairs) == 0 {
			t.Row(r.Harness, r.SessionID, r.Workdir, "—", "—", "—", orDash(r.Origin))
			continue
		}
		for _, p := range r.Pairs {
			authored := "no"
			if p.Authored {
				authored = "yes"
			}
			t.Row(r.Harness, r.SessionID, r.Workdir, orDash(p.Branch), shortHead(p.Head), authored, orDash(r.Origin))
		}
	}
	return t.Flush()
}

// shortHead abbreviates a commit id the way git logs do.
func shortHead(head string) string {
	if len(head) > 12 {
		return head[:12]
	}
	return head
}
