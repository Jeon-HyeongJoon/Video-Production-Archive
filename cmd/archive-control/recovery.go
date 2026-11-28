package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"videoarchive/internal/adapter/archivebundle"
	"videoarchive/internal/adapter/archivepackage"
	"videoarchive/internal/adapter/bootconfig"
	"videoarchive/internal/adapter/sqliteevidence"
	"videoarchive/internal/application/capability"
	"videoarchive/internal/core/archive"
	"videoarchive/internal/core/command"
	"videoarchive/internal/core/vocabulary"
)

func runRecovery(ctx context.Context, args []string, out, stderr io.Writer) error {
	if len(args) == 0 || (args[0] != "save" && args[0] != "restore") {
		return errors.New("usage: archive-control recovery save|restore -config FILE -storage ID")
	}
	flags := flag.NewFlagSet("recovery "+args[0], flag.ContinueOnError)
	flags.SetOutput(stderr)
	cfg := flags.String("config", "config.yaml", "Control configuration including the local SQLite path")
	storageID := flags.String("storage", "", "registered ARCHIVE_PRIMARY destination")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if *storageID == "" || flags.NArg() != 0 {
		return errors.New("a registered archive storage ID is required")
	}
	config, err := bootconfig.Load(*cfg)
	if err != nil {
		return err
	}
	for _, s := range config.Storages {
		if s.StorageID != *storageID || s.Role != vocabulary.StorageArchivePrimary {
			continue
		}
		ledger, err := sqliteevidence.Open(sqliteevidence.RecoveryLedgerPath(config.DatabasePath))
		if err != nil {
			return err
		}
		defer ledger.Close()
		inv, err := capability.Begin(ctx, ledger, capability.Input{Name: "archive.recovery." + args[0], Version: 1,
			Command: command.Envelope{TargetID: s.StorageID, Actor: command.Actor{Type: vocabulary.ActorSystem, ID: "archive-control"}, RequestedVia: "recovery_cli"}}, time.Now)
		if err != nil {
			return err
		}
		report, runErr := recoverStorage(ctx, args[0], s.Root, s.StorageID, config.DatabasePath)
		ref := capability.Reference{}
		if runErr == nil {
			payload, err := json.Marshal(report)
			if err != nil {
				return err
			}
			ref.ResultID = fmt.Sprintf("recovery-report:sha256:%x", sha256.Sum256(payload))
			ref.VerificationReferences = []string{ref.ResultID}
		}
		var failure error
		if runErr != nil {
			code := "CAUSE_UNCLASSIFIED"
			switch {
			case errors.Is(runErr, context.Canceled), errors.Is(runErr, context.DeadlineExceeded):
				failure = runErr
			case errors.Is(runErr, archivepackage.ErrPackageConflict):
				code = "RECOVERY_PACKAGE_CONFLICT"
			case errors.Is(runErr, archivepackage.ErrInvalidPackage), errors.Is(runErr, archivebundle.ErrInvalidRequest):
				code = "RECOVERY_PACKAGE_INVALID"
			case errors.Is(runErr, archivebundle.ErrPackageState):
				code = "RECOVERY_PUBLICATION_CHANGED"
			case errors.Is(runErr, os.ErrNotExist):
				code = "RECOVERY_FILE_MISSING"
			case errors.Is(runErr, os.ErrPermission):
				code = "ACCESS_DENIED"
			}
			if failure == nil {
				failure = &command.ExecutionFailure{Code: code}
			}
		}
		if err := inv.Finish(ctx, s.StorageID, ref, failure); err != nil {
			return errors.Join(runErr, err)
		}
		if runErr != nil {
			return fmt.Errorf("recovery run %s: %w", inv.RunID(), runErr)
		}
		return json.NewEncoder(out).Encode(struct {
			archivepackage.RecoveryReport
			RunID           string `json:"capability_run_id"`
			ReportReference string `json:"report_reference"`
		}{report, inv.RunID(), ref.ResultID})
	}
	return fmt.Errorf("ARCHIVE_PRIMARY storage %q is not configured", *storageID)
}

func recoverStorage(ctx context.Context, action, directory, storageID, database string) (archivepackage.RecoveryReport, error) {
	root, err := archive.OpenStorageRoot(directory)
	if err != nil {
		return archivepackage.RecoveryReport{}, err
	}
	defer root.Close()
	if action == "restore" {
		return archivepackage.RestoreDestination(ctx, root, storageID, database)
	}
	if _, err := os.Stat(database); err != nil {
		return archivepackage.RecoveryReport{}, fmt.Errorf("existing Control DB: %w", err)
	}
	return archivepackage.SaveDestination(ctx, root, storageID, database)
}
