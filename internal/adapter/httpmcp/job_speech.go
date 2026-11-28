package httpmcp

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"strings"

	"videoarchive/internal/application/archivework"
)

type jobMediaReader interface {
	Media(context.Context, string) ([]archivework.VideoInfo, error)
}

type jobSpeechSource struct {
	OriginalAssetID string                      `json:"original_asset_id"`
	RelativePath    string                      `json:"relative_path,omitempty"`
	Checksum        string                      `json:"checksum"`
	InspectionID    string                      `json:"inspection_id,omitempty"`
	DurationMillis  int64                       `json:"duration_millis"`
	Assessment      *archivework.SpeechEvidence `json:"speech_assessment,omitempty"`
}

type jobSpeechPage struct {
	JobID       string            `json:"job_id"`
	SourceCount int               `json:"source_count"`
	Sources     []jobSpeechSource `json:"sources"`
	NextOffset  int               `json:"next_offset,omitempty"`
}

func (handler *Handler) getJobSpeech(w http.ResponseWriter, r *http.Request, call callRequest, jobID string, offset int) {
	reader, ok := handler.work.(jobMediaReader)
	if !ok {
		handler.failTool(w, r, call, http.StatusNotFound, "JOB_MEDIA_NOT_FOUND", jobID)
		return
	}
	media, err := reader.Media(r.Context(), jobID)
	if errors.Is(err, archivework.ErrJobNotFound) {
		handler.failTool(w, r, call, http.StatusNotFound, "JOB_NOT_FOUND", jobID)
		return
	}
	if err != nil {
		handler.failTool(w, r, call, http.StatusInternalServerError, "MCP_JOB_MEDIA_UNAVAILABLE", jobID)
		return
	}
	page := jobSpeechPage{JobID: jobID, SourceCount: len(media), Sources: []jobSpeechSource{}}
	start := min(offset, len(media))
	end := start + min(len(media)-start, 20)
	for _, source := range media[start:end] {
		relative := source.RelativePath
		if !fs.ValidPath(relative) || strings.ContainsAny(relative, "\\:\r\n\x00") {
			relative = ""
		}
		page.Sources = append(page.Sources, jobSpeechSource{
			OriginalAssetID: source.OriginalAssetID, RelativePath: relative, Checksum: source.Checksum,
			InspectionID: source.InspectionID, DurationMillis: source.DurationMillis, Assessment: source.SpeechEvidence(),
		})
	}
	if end < len(media) {
		page.NextOffset = end
	}
	if handler.completeTool(w, r.Context(), call, jobID, "COMPLETED") {
		writeJSON(w, http.StatusOK, map[string]any{"data": page})
	}
}
