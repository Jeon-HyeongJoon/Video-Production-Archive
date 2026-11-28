package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"time"

	"videoarchive/internal/adapter/bootconfig"
	"videoarchive/internal/adapter/sqlitecommand"
	"videoarchive/internal/adapter/sqliteevidence"
	"videoarchive/internal/adapter/windowsvolume"
	"videoarchive/internal/application/archivepreservation"
	"videoarchive/internal/application/capability"
	"videoarchive/internal/core/command"
)

func runPreservation(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "review" && args[0] != "apply" {
		fmt.Fprintln(stderr, "usage: archive-media preservation review|apply -config CONTROL.yaml")
		return 2
	}
	flags := flag.NewFlagSet("preservation "+args[0], flag.ContinueOnError)
	flags.SetOutput(stderr)
	cfg := flags.String("config", "config.yaml", "co-located Control configuration")
	var sel archivepreservation.Selection
	var key string
	var wait bool
	if args[0] == "review" {
		flags.BoolVar(&wait, "wait", false, "wait for the separate Control approval and finish the reviewed request")
		flags.StringVar(&sel.JobID, "job", "", "completed organization Job ID")
		flags.StringVar(&sel.PackageID, "package", "", "published package ID")
		flags.StringVar(&sel.QCID, "qc", "", "completed QC output ID")
		flags.StringVar(&sel.PrimaryID, "primary", "", "registered primary Storage ID")
		flags.StringVar(&sel.ReplicaID, "replica", "", "registered mirror or offsite Storage ID")
	} else {
		flags.StringVar(&key, "card", "", "reviewed execution specification SHA-256")
	}
	if err := flags.Parse(args[1:]); err != nil || flags.NArg() != 0 {
		return 2
	}
	config, err := bootconfig.Load(*cfg)
	if err != nil {
		writeCommandError(stderr, "CONFIGURATION_INVALID", err)
		return 2
	}
	store, err := sqlitecommand.Open(config.DatabasePath)
	if err != nil {
		writeCommandError(stderr, "LEDGER_UNAVAILABLE", err)
		return 1
	}
	defer store.Close()
	s := archivepreservation.Service{Store: store, Storages: config.Storages, Device: windowsvolume.PreservationDevice}
	evidence, err := sqliteevidence.Open(config.DatabasePath)
	if err != nil {
		writeCommandError(stderr, "EVIDENCE_UNAVAILABLE", err)
		return 1
	}
	defer evidence.Close()
	var card archivepreservation.Card
	var runID string
	apply := func() (archivepreservation.Card, string, error) {
		return observePreservation(ctx, evidence, "apply", key, func() (archivepreservation.Card, error) { return s.Apply(ctx, key) })
	}
	if args[0] == "review" {
		card, runID, err = observePreservation(ctx, evidence, "review", sel.PackageID, func() (archivepreservation.Card, error) { return s.Prepare(sel) })
		if err == nil && wait {
			key = card.Spec.Key()
			fmt.Fprintln(stderr, "Approval:", "/archive-commit/"+key)
			ticker := time.NewTicker(time.Second)
			defer ticker.Stop()
			for err == nil && card.Approval == nil {
				select {
				case <-ctx.Done():
					err = ctx.Err()
				case <-ticker.C:
					card, err = s.Card(key)
				}
			}
			if err == nil {
				card, runID, err = apply()
			}
		}
	} else {
		card, runID, err = apply()
	}
	if err != nil {
		writeCommandError(stderr, "PRESERVATION_FAILED", err)
		return 1
	}
	return writeJSON(stdout, map[string]any{"capability_run_id": runID, "card_id": card.Spec.Key(), "approval_path": "/archive-commit/" + card.Spec.Key(), "card": card})
}

func observePreservation(ctx context.Context, sink capability.EvidenceSink, action, target string, execute func() (archivepreservation.Card, error)) (archivepreservation.Card, string, error) {
	if target == "" {
		return archivepreservation.Card{}, "", errors.New("missing preservation target")
	}
	inv, err := capability.Begin(ctx, sink, capability.Input{Name: "archive.preservation." + action, Version: 1, Command: command.Envelope{Actor: command.Actor{Type: command.WorkerActor, ID: "archive-media"}, TargetID: target, RequestedVia: "preservation_cli"}}, time.Now)
	if err != nil {
		return archivepreservation.Card{}, "", err
	}
	card, err := execute()
	var ref capability.Reference
	if err == nil {
		target = card.Spec.Key()
		ref = capability.Reference{ResultID: target, JobID: card.Spec.JobID, VerificationReferences: []string{card.Spec.QCID, card.Spec.QCDigest, card.Spec.Manifest}}
		if r := card.Receipt; r != nil {
			ref.VerificationReferences = append(ref.VerificationReferences, card.CommittedManifest)
			ref.VerificationReferences = append(ref.VerificationReferences, r.Evidence.Approval.ID, r.Evidence.Manifest.ID)
			for _, copy := range r.Evidence.Copies {
				ref.VerificationReferences = append(ref.VerificationReferences, copy.ID)
			}
		}
	}
	return card, inv.RunID(), errors.Join(err, inv.Finish(ctx, target, ref, err))
}
