package main

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	_ "modernc.org/sqlite"

	"videoarchive/internal/core/archiverun"
	"videoarchive/internal/core/command"
	"videoarchive/internal/core/intake"
	"videoarchive/internal/core/organization"
	"videoarchive/internal/core/vocabulary"
)

const previewUsage = "classificationcheck preview -db control.db -rules candidate.yaml RUN_ID [RUN_ID ...]"

type previewReport struct {
	CandidateSHA256 string       `json:"candidate_yaml_sha256"`
	Runs            []runPreview `json:"runs"`
}

type runPreview struct {
	ID             string          `json:"archive_run_id"`
	Volume         string          `json:"workspace_drive_id"`
	Revision       uint64          `json:"input_revision"`
	RecordedRules  string          `json:"recorded_yaml_sha256,omitempty"`
	RecordedVideos int             `json:"recorded_expected_videos"`
	ProposedVideos int             `json:"proposed_expected_videos"`
	Affected       []string        `json:"affected_folders"`
	Folders        []folderPreview `json:"folders"`
}

type folderPreview struct {
	Folder     string          `json:"folder"`
	DecisionID string          `json:"recorded_decision_id"`
	Recorded   decisionPreview `json:"recorded"`
	Proposed   decisionPreview `json:"proposed"`
}

type decisionPreview struct {
	Disposition    vocabulary.OrganizationDisposition `json:"disposition"`
	Role           string                             `json:"folder_role"`
	ExpectedVideos int                                `json:"expected_videos"`
	Sources        []sourcePreview                    `json:"sources"`
	OrderedCuts    []cutPreview                       `json:"ordered_cuts,omitempty"`
}

type sourcePreview struct {
	Path            string `json:"relative_path"`
	AssetID         string `json:"original_asset_id"`
	InspectionID    string `json:"inspection_id"`
	Role            string `json:"selected_role,omitempty"`
	Profile         string `json:"profile_reference,omitempty"`
	HoldReason      string `json:"hold_reason,omitempty"`
	MatchedOriginal string `json:"matched_original,omitempty"`
}

type cutPreview struct {
	Path        string `json:"relative_path"`
	StartMillis int64  `json:"start_millis"`
}

func preview(args []string, out io.Writer) error {
	flags := flag.NewFlagSet("preview", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	dbPath := flags.String("db", "", "local Control SQLite database path")
	rulesPath := flags.String("rules", "", "candidate v4 classification YAML path")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, err = fmt.Fprintln(out, previewUsage)
			return err
		}
		return fmt.Errorf("%w\nusage: %s", err, previewUsage)
	}
	if *dbPath == "" || *rulesPath == "" || flags.NArg() == 0 {
		return fmt.Errorf("usage: %s", previewUsage)
	}
	ids := slices.Clone(flags.Args())
	slices.Sort(ids)
	for i, id := range ids {
		if strings.TrimSpace(id) == "" || (i > 0 && id == ids[i-1]) {
			return fmt.Errorf("empty or repeated ArchiveRun ID %q", id)
		}
	}
	data, err := os.ReadFile(*rulesPath)
	if err != nil {
		return err
	}
	rules, err := organization.ParseClassificationRules(data)
	if err != nil {
		return fmt.Errorf("candidate rules %q: %w", *rulesPath, err)
	}
	db, checkSnapshot, err := openPreviewDB(*dbPath)
	if err != nil {
		return err
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("open read-only Control database: %w", err)
	}
	defer tx.Rollback()
	report := previewReport{CandidateSHA256: fmt.Sprintf("%x", sha256.Sum256(data))}
	for _, id := range ids {
		run, err := previewRun(tx, id, rules)
		if err != nil {
			return fmt.Errorf("ArchiveRun %q: %w", id, err)
		}
		report.Runs = append(report.Runs, run)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if err := checkSnapshot(); err != nil {
		return err
	}
	encoder := json.NewEncoder(out)
	encoder.SetIndent("", "  ")
	return encoder.Encode(report)
}

// A live WAL reader needs SQLite's shared index and read transaction. For a
// standalone database, immutable mode also prevents SQLite from creating WAL
// sidecars. Discard that result if the file or journal changes during the read.
func openPreviewDB(name string) (*sql.DB, func() error, error) {
	name, err := filepath.Abs(name)
	if err != nil {
		return nil, nil, err
	}
	// WAL and journal sidecars live beside the actual database, even if an
	// operator selects it through a symlink.
	name, err = filepath.EvalSymlinks(name)
	if err != nil {
		return nil, nil, err
	}
	file, err := os.Stat(name)
	if err != nil {
		return nil, nil, err
	}
	if !file.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("Control database %q must be a regular file", name)
	}
	query := url.Values{"mode": {"ro"}, "readonly_shm": {"1"}}
	check := func() error { return nil }
	_, walErr := os.Stat(name + "-wal")
	_, journalErr := os.Stat(name + "-journal")
	for _, err := range []error{walErr, journalErr} {
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, nil, err
		}
	}
	if walErr == nil {
		if _, err := os.Stat(name + "-shm"); err != nil {
			return nil, nil, fmt.Errorf("Control WAL requires its shared-memory index or a SQLite backup: %w", err)
		}
	} else if journalErr != nil {
		query.Set("immutable", "1")
		check = func() error {
			current, err := os.Stat(name)
			if err != nil {
				return err
			}
			_, walErr := os.Stat(name + "-wal")
			_, journalErr := os.Stat(name + "-journal")
			if !os.SameFile(file, current) || file.Size() != current.Size() || !file.ModTime().Equal(current.ModTime()) ||
				!errors.Is(walErr, os.ErrNotExist) || !errors.Is(journalErr, os.ErrNotExist) {
				return fmt.Errorf("Control database changed while reading its standalone snapshot; retry the preview")
			}
			return nil
		}
	}
	uri := url.URL{Scheme: "file", Path: "/" + strings.TrimPrefix(filepath.ToSlash(name), "/"), RawQuery: query.Encode()}
	db, err := sql.Open("sqlite", uri.String())
	return db, check, err
}

func previewRun(tx *sql.Tx, id string, rules *organization.ClassificationRules) (runPreview, error) {
	snapshot := command.Snapshot{TargetID: id}
	err := tx.QueryRow("SELECT revision, state FROM aggregate_states WHERE target_id = ?", id).Scan(&snapshot.Revision, &snapshot.State)
	if err != nil {
		return runPreview{}, fmt.Errorf("read pinned ArchiveRun: %w", err)
	}
	run, err := archiverun.Decode(snapshot)
	if err != nil {
		return runPreview{}, fmt.Errorf("decode pinned ArchiveRun: %w", err)
	}
	if run.ClassificationPolicy != organization.DrivePolicyVersion {
		return runPreview{}, fmt.Errorf("require a v4 ArchiveRun, recorded classification policy is %d", run.ClassificationPolicy)
	}
	var data []byte
	if err := tx.QueryRow("SELECT payload FROM archive_organization_runs WHERE archive_run_id = ?", id).Scan(&data); err != nil {
		return runPreview{}, fmt.Errorf("read original organization receipt: %w", err)
	}
	var receipt organization.ArchiveOrganizationReceipt
	if err := json.Unmarshal(data, &receipt); err != nil {
		return runPreview{}, fmt.Errorf("decode original organization receipt: %w", err)
	}
	if receipt.ID != run.ID || receipt.InputRevision != run.FolderDiscoveryRevision || receipt.WorkspaceDriveID != run.SourceVolumeID ||
		receipt.IdempotencyKey != run.StartIdempotencyKey || receipt.WorkerID != run.WorkerID || receipt.SessionID == "" || receipt.CompletedAt.IsZero() {
		return runPreview{}, fmt.Errorf("original receipt does not match the pinned ArchiveRun")
	}
	files := make(map[string]organization.CoordinatedFile, len(receipt.Files))
	for _, f := range receipt.Files {
		if _, duplicate := files[f.RelativePath]; duplicate || f.RelativePath == "" || f.ObservationID == "" || f.OriginalAssetID == "" || f.InspectionID == "" {
			return runPreview{}, fmt.Errorf("incomplete or duplicate receipt file %q", f.RelativePath)
		}
		files[f.RelativePath] = f
	}
	if len(receipt.Folders) != len(run.FolderIDs) || len(run.ClassificationContexts) != len(run.FolderIDs) {
		return runPreview{}, fmt.Errorf("pinned folder scope, contexts and receipt folders differ")
	}
	decisions := make(map[string]organization.OrganizationDecision, len(run.FolderIDs))
	originals := make(organization.CameraOriginalIndex)
	for _, f := range receipt.Folders {
		d := f.Decision
		if _, seen := decisions[f.Folder]; seen || d.Folder != f.Folder || d.PolicyVersion != run.ClassificationPolicy ||
			d.WorkspaceDriveID != run.SourceVolumeID || d.InputRevision != run.FolderDiscoveryRevision || d.ID == "" ||
			d.Sequence != 1 || d.DecidedByType != vocabulary.ActorSystem || d.DecidedAt.IsZero() || len(d.Inputs) == 0 {
			return runPreview{}, fmt.Errorf("folder %q lacks an original v4 automatic decision and its inspected inputs", f.Folder)
		}
		if run.ClassificationRulesSHA256 != "" && d.ClassificationRulesSHA256 != run.ClassificationRulesSHA256 {
			return runPreview{}, fmt.Errorf("folder %q recorded decision does not match the pinned rules digest", f.Folder)
		}
		for _, input := range d.Inputs {
			link, ok := files[input.RelativePath]
			if !ok || link.OriginalAssetID != input.OriginalAssetID || link.InspectionID != input.Inspection.ID ||
				input.Inspection.OriginalAssetID != input.OriginalAssetID || input.Inspection.SizeBytes <= 0 {
				return runPreview{}, fmt.Errorf("folder %q has incomplete or inconsistent inspection links for %q", f.Folder, input.RelativePath)
			}
			delete(files, input.RelativePath)
			originals.Observe(input.RelativePath, uint64(input.Inspection.SizeBytes))
		}
		decisions[f.Folder] = d
	}
	if len(files) > 0 {
		return runPreview{}, fmt.Errorf("%d original receipt file(s) have no decision input", len(files))
	}
	policy := organization.DefaultPolicy()
	policy.Version, policy.Rules = run.ClassificationPolicy, rules
	result := runPreview{ID: id, Volume: run.SourceVolumeID, Revision: run.FolderDiscoveryRevision,
		RecordedRules: run.ClassificationRulesSHA256, Affected: []string{}}
	slices.Sort(run.FolderIDs)
	for _, folder := range run.FolderIDs {
		d, ok := decisions[folder]
		ctx, pinned := run.ClassificationContexts[folder]
		if !ok || !pinned || ctx.InputRevision != run.FolderDiscoveryRevision {
			return runPreview{}, fmt.Errorf("folder %q is missing its decision or pinned classification context for revision %d", folder, run.FolderDiscoveryRevision)
		}
		if !digest.MatchString(ctx.ListingDigest) {
			return runPreview{}, fmt.Errorf("folder %q lacks a valid pinned listing digest", folder)
		}
		before, err := summarizeDecision(d)
		if err != nil {
			return runPreview{}, fmt.Errorf("folder %q recorded decision: %w", folder, err)
		}
		proposed, err := organization.Classify(organization.AutoRequest{
			DecisionID: d.ID, WorkspaceDriveID: run.SourceVolumeID, Folder: folder, InputRevision: d.InputRevision,
			Inputs: d.Inputs, DecidedAt: d.DecidedAt, Policy: policy, EventContext: ctx, CameraOriginals: originals,
		})
		if err != nil {
			return runPreview{}, fmt.Errorf("classify folder %q: %w", folder, err)
		}
		after, err := summarizeDecision(proposed)
		if err != nil {
			return runPreview{}, fmt.Errorf("folder %q proposed decision: %w", folder, err)
		}
		result.RecordedVideos += before.ExpectedVideos
		result.ProposedVideos += after.ExpectedVideos
		if !reflect.DeepEqual(before, after) {
			result.Affected = append(result.Affected, folder)
		}
		result.Folders = append(result.Folders, folderPreview{Folder: folder, DecisionID: d.ID, Recorded: before, Proposed: after})
	}
	return result, nil
}

func summarizeDecision(d organization.OrganizationDecision) (decisionPreview, error) {
	if d.SourceRole == nil || d.SourceRole.Role == "" || len(d.Inputs) == 0 || len(d.OrderedOriginalAssetIDs) != len(d.Inputs) {
		return decisionPreview{}, fmt.Errorf("missing folder role, inspected inputs or original order")
	}
	result := decisionPreview{Disposition: d.Disposition, Role: d.SourceRole.Role}
	reasons := make(map[string]string)
	switch d.Disposition {
	case vocabulary.OrganizationHold:
		if d.ClassificationEvidence == nil || d.ClassificationEvidence.State != "RECORDED" || len(d.HoldReasons) == 0 {
			return decisionPreview{}, fmt.Errorf("missing recorded HOLD evidence")
		}
		for _, f := range d.ClassificationEvidence.Files {
			reasons[f.RelativePath] = f.ReasonCode
		}
	case vocabulary.OrganizationRenderRecordings:
		result.ExpectedVideos = len(d.Inputs)
	case vocabulary.OrganizationCompileSourceSequence:
		result.ExpectedVideos = 1
		timeline, err := organization.BuildSourceTimeline(d.ID, d.Sequence, d)
		if err != nil {
			return decisionPreview{}, err
		}
		for i, input := range d.Inputs {
			start := int64(0)
			if i > 0 {
				start = timeline.Markers[i-1].AtMillis
			}
			result.OrderedCuts = append(result.OrderedCuts, cutPreview{Path: input.RelativePath, StartMillis: start})
		}
	default:
		return decisionPreview{}, fmt.Errorf("unexpected automatic v4 disposition %q", d.Disposition)
	}
	for i, input := range d.Inputs {
		if d.OrderedOriginalAssetIDs[i] != input.OriginalAssetID {
			return decisionPreview{}, fmt.Errorf("original order disagrees with input %q", input.RelativePath)
		}
		source := sourcePreview{Path: input.RelativePath, AssetID: input.OriginalAssetID, InspectionID: input.Inspection.ID, MatchedOriginal: input.MatchedOriginal}
		if d.Disposition == vocabulary.OrganizationHold {
			source.HoldReason = reasons[input.RelativePath]
			if source.HoldReason == "" {
				return decisionPreview{}, fmt.Errorf("missing HOLD evidence for %q", input.RelativePath)
			}
		} else {
			if input.RenderSelection == nil || input.RenderSelection.Role == "" || input.RenderSelection.ProfileReference == "" {
				return decisionPreview{}, fmt.Errorf("missing role or render profile for %q", input.RelativePath)
			}
			source.Role, source.Profile = input.RenderSelection.Role, input.RenderSelection.ProfileReference
		}
		result.Sources = append(result.Sources, source)
	}
	slices.SortFunc(result.Sources, func(a, b sourcePreview) int { return intake.CompareRelativePaths(a.Path, b.Path) })
	return result, nil
}
