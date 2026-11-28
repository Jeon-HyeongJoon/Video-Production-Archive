// Command classificationcheck reviews v4 receipts against independent labels
// or previews candidate classification rules against recorded ArchiveRuns.
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"

	"videoarchive/internal/core/organization"
	"videoarchive/internal/core/vocabulary"
)

type label struct {
	Path        string                             `json:"relative_path"`
	Checksum    string                             `json:"sha256"`
	Role        string                             `json:"role"`
	Disposition vocabulary.OrganizationDisposition `json:"disposition"`
}

type sample struct {
	Volume   string  `json:"workspace_drive_id"`
	Revision uint64  `json:"input_revision"`
	Review   string  `json:"review_reference"`
	Files    []label `json:"files"`
}

type result struct {
	Matched int `json:"matched"`
	Labeled int `json:"labeled"`
}

type report struct {
	Run      string `json:"archive_run_id"`
	Volume   string `json:"workspace_drive_id"`
	Revision uint64 `json:"input_revision"`
	Review   string `json:"review_reference"`
	result
	Unlabeled   int               `json:"unlabeled"`
	ByRole      map[string]result `json:"by_expected_role"`
	Differences []string          `json:"differences,omitempty"`
}

var digest = regexp.MustCompile("^[a-f0-9]{64}$")

func compare(receipt organization.ArchiveOrganizationReceipt, labels sample) (report, error) {
	if receipt.ID == "" || labels.Volume == "" || labels.Volume != receipt.WorkspaceDriveID ||
		labels.Revision == 0 || labels.Revision != receipt.InputRevision || strings.TrimSpace(labels.Review) == "" || len(labels.Files) == 0 {
		return report{}, fmt.Errorf("require review reference and labels for the same volume and revision as the receipt")
	}
	observed := map[string]label{}
	for _, folder := range receipt.Folders {
		d := folder.Decision
		if d.PolicyVersion != organization.DrivePolicyVersion || d.InputRevision != labels.Revision || d.WorkspaceDriveID != labels.Volume {
			return report{}, fmt.Errorf("decision %s has a different policy, revision or volume", d.ID)
		}
		for _, input := range d.Inputs {
			v := label{Path: input.RelativePath, Checksum: input.Inspection.OriginalChecksum, Disposition: d.Disposition}
			if d.Disposition == vocabulary.OrganizationHold {
				v.Role = "HOLD"
			} else if input.RenderSelection != nil {
				v.Role = input.RenderSelection.Role
			}
			if _, duplicate := observed[v.Path]; duplicate {
				return report{}, fmt.Errorf("duplicate receipt path %q", v.Path)
			}
			observed[v.Path] = v
		}
	}
	out := report{Run: receipt.ID, Volume: labels.Volume, Revision: labels.Revision, Review: labels.Review, ByRole: map[string]result{}}
	seen := map[string]bool{}
	for _, want := range labels.Files {
		if want.Path == "" || seen[want.Path] || !digest.MatchString(want.Checksum) ||
			(want.Role != organization.RoleSource && want.Role != organization.RoleRecording && want.Role != "HOLD") ||
			!want.Disposition.Valid() || ((want.Role == "HOLD") != (want.Disposition == vocabulary.OrganizationHold)) {
			return report{}, fmt.Errorf("invalid or repeated label %q", want.Path)
		}
		seen[want.Path] = true
		out.Labeled++
		count := out.ByRole[want.Role]
		count.Labeled++
		got, found := observed[want.Path]
		if found && got.Checksum != want.Checksum {
			return report{}, fmt.Errorf("reviewed bytes differ from receipt for %q", want.Path)
		}
		if got == want {
			out.Matched++
			count.Matched++
		} else {
			out.Differences = append(out.Differences, fmt.Sprintf("%s: expected %s/%s, observed %s/%s", want.Path, want.Role, want.Disposition, got.Role, got.Disposition))
		}
		out.ByRole[want.Role] = count
	}
	for _, file := range receipt.Files {
		if !seen[file.RelativePath] {
			out.Unlabeled++
		}
	}
	return out, nil
}

func readJSON(name string, target any) error {
	data, err := os.ReadFile(name)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, target)
}

func run(args []string) error {
	if len(args) > 0 && args[0] == "preview" {
		return preview(args[1:], os.Stdout)
	}
	if len(args) != 2 {
		return fmt.Errorf("usage: classificationcheck receipt.json reviewed-labels.json\n       %s", previewUsage)
	}
	var r organization.ArchiveOrganizationReceipt
	var s sample
	if err := readJSON(args[0], &r); err != nil {
		return err
	}
	if err := readJSON(args[1], &s); err != nil {
		return err
	}
	score, err := compare(r, s)
	if err != nil {
		return err
	}
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(score); err != nil {
		return err
	}
	if score.Matched != score.Labeled {
		return fmt.Errorf("reviewed classifications differ")
	}
	return nil
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
