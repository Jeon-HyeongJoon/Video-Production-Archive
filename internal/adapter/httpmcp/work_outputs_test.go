package httpmcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"videoarchive/internal/application/archiveintakeworkspace"
	"videoarchive/internal/application/archivework"
	"videoarchive/internal/application/archivistcontrol"
	"videoarchive/internal/application/archivistloop"
	"videoarchive/internal/core/archivistruntime"
	"videoarchive/internal/core/vocabulary"
)

type completedRunReader map[string]archivework.View

func (runs completedRunReader) Detail(_ context.Context, id string) (archivework.View, error) {
	view, ok := runs[id]
	if !ok {
		return archivework.View{}, archivework.ErrWorkNotFound
	}
	return view, nil
}

// Requirement: MCP-021
func TestBoundWorkListsPublishedPackagesWithoutDriveSelection(t *testing.T) {
	const runID = "RUN-MIXED-ASSEMBLY"
	const tool = "archive.work.outputs.list.v1"
	const vjID, pgmID = "VP-20261125-cfc1d13c9c4a", "VP-20261125-ae20085b8864"
	ref := archivistruntime.WorkReference{Kind: archivistruntime.WorkArchiveRun, WorkID: runID, Revision: 1}
	h := holdReviewMCPHandler(t, nil)
	var calls []archivistcontrol.ToolCallProjection
	h.archivists = fixtureArchivistRuntime{work: &ref, selectionErr: true, recordedCalls: &calls}
	run := archivework.View{Summary: archivework.Summary{WorkID: runID, Kind: archivework.ArchiveRunWork}, CompletedWork: []archiveintakeworkspace.CompletedWorkView{
		{ArchiveRunID: runID, ArchivePackageID: vjID, ArchiveRelativePath: "2026-11-25_VJ__cfc1d13c9c4a", ArchiveVideoFileName: "VJ.mp4", Disposition: vocabulary.OrganizationCompileSourceSequence, ProfileReference: "archive-1080p-20mbps@v1", SourceVideoCount: 3},
		{ArchiveRunID: runID, ArchivePackageID: pgmID, ArchiveRelativePath: "2026-11-25_행사 녹화__ae20085b8864", ArchiveVideoFileName: "행사 녹화.mp4", Disposition: vocabulary.OrganizationRenderRecordings, ProfileReference: "archive-1080p-6mbps@v1", SourceVideoCount: 1},
		{ArchiveRunID: "NEWER-RUN", ArchivePackageID: "OTHER-PACKAGE", ArchiveVideoFileName: "다른 녹화.mp4"},
	}}
	works := completedRunReader{runID: run}
	h.work = works
	call := func(name, args string) *httptest.ResponseRecorder {
		return mcpTestRequest(h, http.MethodPost, "/mcp/v1/call", archiveToolCall("READ", name, args), "secret")
	}
	type video struct {
		PackageID     string                             `json:"archive_package_id"`
		Disposition   vocabulary.OrganizationDisposition `json:"disposition"`
		Profile       string                             `json:"profile_reference"`
		Sources       int                                `json:"source_video_count"`
		RelativeVideo string                             `json:"relative_video"`
	}
	read := func(args string) ([]video, string) {
		t.Helper()
		r := call(tool, args)
		var result struct {
			Data struct {
				RunID   string  `json:"archive_run_id"`
				Outputs []video `json:"published_outputs"`
				Next    string  `json:"next_after_package_id"`
			} `json:"data"`
		}
		if r.Code != http.StatusOK || json.Unmarshal(r.Body.Bytes(), &result) != nil || result.Data.RunID != runID {
			t.Fatalf("bound result lookup: %d %s", r.Code, r.Body)
		}
		return result.Data.Outputs, result.Data.Next
	}
	list := mcpTestRequest(h, http.MethodGet, "/mcp/v1/tools", "", "secret")
	var advertised struct {
		Data []archivistloop.AvailableTool `json:"data"`
	}
	if list.Code != http.StatusOK || json.Unmarshal(list.Body.Bytes(), &advertised) != nil {
		t.Fatal(list.Body.String())
	}
	_, mapping := archivistloop.SelectTools(advertised.Data)
	if mapping["archive_work_outputs_list_v1"].Name != tool {
		t.Fatalf("model tool unavailable: %s", list.Body)
	}
	got, next := read("{}")
	if !slices.ContainsFunc(calls, func(c archivistcontrol.ToolCallProjection) bool {
		return c.ToolName == tool && c.State == "COMPLETED" && c.TargetID == runID
	}) {
		t.Fatal("missing bound result lookup receipt", calls)
	}
	want := []video{
		{pgmID, vocabulary.OrganizationRenderRecordings, "archive-1080p-6mbps@v1", 1, "2026-11-25_행사 녹화__ae20085b8864/행사 녹화.mp4"},
		{vjID, vocabulary.OrganizationCompileSourceSequence, "archive-1080p-20mbps@v1", 3, "2026-11-25_VJ__cfc1d13c9c4a/VJ.mp4"},
	}
	if next != "" || !slices.Equal(got, want) {
		t.Fatalf("published outputs %v, next %q", got, next)
	}
	if r := call(ToolArchiveRunStatus, "{}"); r.Code != http.StatusConflict || !strings.Contains(r.Body.String(), "MCP_DRIVE_SELECTION_REQUIRED") {
		t.Fatal(r.Code, r.Body)
	}
	if r := call(tool, `{"work_id":"NEWER-RUN"}`); r.Code != http.StatusBadRequest {
		t.Fatal(r.Code, r.Body)
	}
	for i := range 20 {
		run.CompletedWork = append(run.CompletedWork, archiveintakeworkspace.CompletedWorkView{ArchiveRunID: runID, ArchivePackageID: fmt.Sprintf("LEGACY-%02d", i), ArchiveRelativePath: `C:/old/archive`, ArchiveVideoFileName: "legacy.mp4"})
	}
	works[runID] = run
	page, cursor := read("{}")
	if len(page) != 20 || cursor != page[len(page)-1].PackageID || page[0].RelativeVideo != "" {
		t.Fatal(page, cursor)
	}
	last, next := read(fmt.Sprintf(`{"after_package_id":%q}`, cursor))
	if next != "" || !slices.Equal(last, want) {
		t.Fatal(last, next)
	}
	for _, runtime := range []fixtureArchivistRuntime{{selection: archiveIntakeSelectionFixture(t)}, {work: &archivistruntime.WorkReference{Kind: archivistruntime.WorkJob, WorkID: runID, Revision: 1}}} {
		h.archivists = runtime
		r := call(tool, "{}")
		if r.Code != http.StatusConflict || strings.Contains(r.Body.String(), vjID) {
			t.Fatal(r.Code, r.Body)
		}
	}
}
