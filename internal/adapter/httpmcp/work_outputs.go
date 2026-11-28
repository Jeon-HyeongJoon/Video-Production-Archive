package httpmcp

import (
	"errors"
	"io/fs"
	"net/http"
	"path"
	"slices"
	"strings"

	"videoarchive/internal/application/archiveintakeworkspace"
	"videoarchive/internal/application/archivework"
	"videoarchive/internal/application/archivistcontrol"
	"videoarchive/internal/core/archivistruntime"
	"videoarchive/internal/core/vocabulary"
)

type publishedWorkVideo struct {
	archiveintakeworkspace.WorkPublicationEvidence
	JobID            string                             `json:"job_id,omitempty"`
	ArchivePackageID string                             `json:"archive_package_id"`
	Disposition      vocabulary.OrganizationDisposition `json:"disposition,omitempty"`
	ProfileReference string                             `json:"profile_reference,omitempty"`
	SourceVideoCount int                                `json:"source_video_count,omitempty"`
	RelativeVideo    string                             `json:"relative_video,omitempty"`
	NextCheck        string                             `json:"verification_next_check,omitempty"`
}

func (handler *Handler) listWorkOutputs(writer http.ResponseWriter, request *http.Request, call callRequest) {
	if handler.work == nil {
		handler.failTool(writer, request, call, http.StatusNotFound, "MCP_CAPABILITY_NOT_FOUND", "")
		return
	}
	var input struct {
		AfterPackageID string `json:"after_package_id"`
	}
	if len(call.Input) > 0 && !decodeToolInput(call.Input, &input) {
		handler.failTool(writer, request, call, http.StatusBadRequest, "MCP_INPUT_INVALID", "")
		return
	}
	ctx := request.Context()
	ref, err := handler.archivists.TurnWorkReference(ctx, call.SessionID, call.TurnID)
	if err != nil && !errors.Is(err, archivistcontrol.ErrWorkReferenceNotBound) {
		handler.failTool(writer, request, call, http.StatusInternalServerError, "MCP_WORK_REFERENCE_LOOKUP_FAILED", "")
		return
	}
	if ref.Kind != archivistruntime.WorkArchiveRun || err != nil {
		handler.failTool(writer, request, call, http.StatusConflict, "MCP_ARCHIVE_RUN_REFERENCE_REQUIRED", "")
		return
	}
	view, err := handler.work.Detail(ctx, ref.WorkID)
	if errors.Is(err, archivework.ErrWorkNotFound) {
		handler.failTool(writer, request, call, http.StatusNotFound, "MCP_WORK_NOT_FOUND", ref.WorkID)
		return
	}
	if err != nil || view.Summary.WorkID != ref.WorkID || view.Summary.Kind != archivework.ArchiveRunWork {
		handler.failTool(writer, request, call, http.StatusInternalServerError, "MCP_WORK_OUTPUTS_UNAVAILABLE", ref.WorkID)
		return
	}
	page := struct {
		ArchiveRunID       string               `json:"archive_run_id"`
		PublishedOutputs   []publishedWorkVideo `json:"published_outputs"`
		NextAfterPackageID string               `json:"next_after_package_id,omitempty"`
	}{ArchiveRunID: ref.WorkID, PublishedOutputs: []publishedWorkVideo{}}
	for _, item := range view.CompletedWork {
		if item.ArchiveRunID != ref.WorkID || item.ArchivePackageID <= input.AfterPackageID {
			continue
		}
		row := publishedWorkVideo{JobID: item.JobID, ArchivePackageID: item.ArchivePackageID, Disposition: item.Disposition, ProfileReference: item.ProfileReference, SourceVideoCount: item.SourceVideoCount}
		row.WorkPublicationEvidence = item.WorkPublicationEvidence
		if row.SubtitleState == "" {
			row.SubtitleState = "UNVERIFIED"
		}
		if row.CutMarkersState == "" {
			row.CutMarkersState = "UNVERIFIED"
		}
		if row.SubtitleState == "UNVERIFIED" || row.CutMarkersState == "UNVERIFIED" {
			row.NextCheck = "RECHECK_PUBLISHED_PACKAGE"
		}
		name := item.ArchiveVideoFileName
		relative := item.ArchiveRelativePath + "/" + name
		if fs.ValidPath(relative) && path.Base(name) == name && !strings.ContainsAny(relative, "\\:\r\n\x00") {
			row.RelativeVideo = relative
		}
		page.PublishedOutputs = append(page.PublishedOutputs, row)
	}
	slices.SortFunc(page.PublishedOutputs, func(a, b publishedWorkVideo) int {
		return strings.Compare(a.ArchivePackageID, b.ArchivePackageID)
	})
	const pageSize = 20
	if len(page.PublishedOutputs) > pageSize {
		page.PublishedOutputs = page.PublishedOutputs[:pageSize]
		page.NextAfterPackageID = page.PublishedOutputs[pageSize-1].ArchivePackageID
	}
	if !handler.completeTool(writer, ctx, call, ref.WorkID, "COMPLETED") {
		return
	}
	writeJSON(writer, http.StatusOK, map[string]any{"data": page})
}
