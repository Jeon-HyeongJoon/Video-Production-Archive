package main

import (
	"strings"
	"testing"

	"videoarchive/internal/core/mediaanalysis"
	"videoarchive/internal/core/organization"
	"videoarchive/internal/core/vocabulary"
)

// Requirement: ORG-031
func TestClassificationReviewCountsOnlyTheIndependentlyLabeledSample(t *testing.T) {
	const folder = "391216-행사/카드1"
	sum := strings.Repeat("a", 64)
	s := sample{Volume: "drive", Revision: 19, Review: "controlled acquisition sheet 1", Files: []label{
		{folder + "/a.mov", sum, organization.RoleSource, vocabulary.OrganizationRenderRecordings},
		{folder + "/b.mov", sum, organization.RoleRecording, vocabulary.OrganizationRenderRecordings},
	}}
	r := organization.ArchiveOrganizationReceipt{ID: "run", InputRevision: 19, WorkspaceDriveID: "drive"}
	d := organization.OrganizationDecision{PolicyVersion: 4, InputRevision: 19, WorkspaceDriveID: "drive", Disposition: vocabulary.OrganizationRenderRecordings}
	for _, name := range []string{"a.mov", "b.mov", "unreviewed.mov"} {
		rel := folder + "/" + name
		d.Inputs = append(d.Inputs, organization.Input{RelativePath: rel, Inspection: mediaanalysis.MediaInspection{OriginalChecksum: sum},
			RenderSelection: &organization.RenderSelection{Role: organization.RoleSource}})
		r.Files = append(r.Files, organization.CoordinatedFile{RelativePath: rel})
	}
	r.Folders = []organization.CoordinatedFolder{{Folder: folder, Decision: d}}
	score, err := compare(r, s)
	if err != nil || score.Labeled != 2 || score.Matched != 1 || score.Unlabeled != 1 ||
		score.ByRole[organization.RoleRecording] != (result{0, 1}) || len(score.Differences) != 1 {
		t.Fatalf("incorrect labeled denominator or hidden error: %+v %v", score, err)
	}
	r.Folders[0].Decision.Inputs[1].RenderSelection.Role = organization.RoleRecording
	score, err = compare(r, s)
	if err != nil || score.Matched != 2 || score.Labeled != 2 {
		t.Fatal(score, err)
	}
	r.Folders[0].Decision.Inputs = r.Folders[0].Decision.Inputs[:1]
	score, err = compare(r, s)
	if err != nil || score.Matched != 1 || score.Labeled != 2 || len(score.Differences) != 1 {
		t.Fatal(score, err)
	}
	s.Files[0].Checksum = strings.Repeat("c", 64)
	if _, err := compare(r, s); err == nil {
		t.Fatal("accepted different bytes")
	}
	s.Files[0].Checksum = sum
	s.Revision++
	if _, err := compare(r, s); err == nil {
		t.Fatal("accepted stale labels")
	}
}
