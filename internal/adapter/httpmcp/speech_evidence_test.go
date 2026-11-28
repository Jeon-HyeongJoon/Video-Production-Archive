package httpmcp

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path"
	"reflect"
	"strings"
	"testing"

	"videoarchive/internal/adapter/archivebundle"
	"videoarchive/internal/adapter/httpcontrol"
	"videoarchive/internal/application/archivework"
	"videoarchive/internal/core/archivistruntime"
	"videoarchive/internal/core/mediaanalysis"
	"videoarchive/internal/core/security"
)

type manySpeechSources struct {
	completedRunReader
	media []archivework.VideoInfo
}

func (r manySpeechSources) Media(_ context.Context, id string) ([]archivework.VideoInfo, error) {
	if id != "job-many" {
		return nil, archivework.ErrJobNotFound
	}
	return r.media, nil
}

// Requirement: SPH-003
func TestOriginalSpeechEvidenceReachesJobArchivistAndDestination(t *testing.T) {
	t.Run("bounded source pages", func(t *testing.T) {
		h := holdReviewMCPHandler(t, nil)
		fixture := manySpeechSources{}
		for i := range 21 {
			fixture.media = append(fixture.media, archivework.VideoInfo{OriginalAssetID: fmt.Sprintf("source-%02d", i)})
		}
		fixture.media[0].RelativePath = "C:/legacy/source.mp4"
		h.work = fixture
		for _, tc := range []struct{ offset, count, next int }{{0, 20, 20}, {20, 1, 0}, {22, 0, 0}} {
			args := fmt.Sprintf(`{"job_id":"job-many","view":"speech","offset":%d}`, tc.offset)
			r := mcpTestRequest(h, http.MethodPost, "/mcp/v1/call", archiveToolCall("PAGE", ToolJobsGet, args), "secret")
			var response struct{ Data jobSpeechPage }
			if r.Code != http.StatusOK || json.Unmarshal(r.Body.Bytes(), &response) != nil || response.Data.SourceCount != 21 ||
				len(response.Data.Sources) != tc.count || response.Data.NextOffset != tc.next || strings.Contains(r.Body.String(), "C:/legacy") {
				t.Fatal(tc, r.Code, r.Body)
			}
			for i, item := range response.Data.Sources {
				if item.OriginalAssetID != fixture.media[tc.offset+i].OriginalAssetID {
					t.Fatal(tc, item)
				}
			}
		}
	})
	const folder, cut, recording = "촬영물/391216-행사/카드1", "C0001.MP4", "PGM-녹화.MP4"
	first := int64(800)
	model := strings.Repeat("c", 64)
	for _, tc := range []struct {
		name        string
		assessments map[string]*mediaanalysis.SpeechAssessment
	}{
		{"measured", map[string]*mediaanalysis.SpeechAssessment{
			cut:       {Decision: mediaanalysis.SpeechTranscribe, Reason: "SPEECH_DETECTED", Method: "fixture@1", ModelSHA256: model, StreamIndex: 1, AnalyzedMillis: 1000, Windows: 5, SpeechMillis: 200, CrowdMillis: 400, FirstSpeechMillis: &first, SpeechRanges: []mediaanalysis.SpeechRange{{StartMillis: 800, EndMillis: 1000}}},
			recording: {Decision: mediaanalysis.SpeechSkip, Reason: "MUSIC_OR_SINGING", Method: "fixture@1", ModelSHA256: model, StreamIndex: 1, AnalyzedMillis: 1000, Windows: 5, MusicMillis: 1000},
		}},
		{"review and legacy", map[string]*mediaanalysis.SpeechAssessment{
			cut: {Decision: mediaanalysis.SpeechReview, Reason: "INCOMPLETE_AUDIO", Method: "fixture@1", ModelSHA256: model, StreamIndex: 1, AnalyzedMillis: 200, Windows: 1},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fix := publishTestEvent(t, folder, recording, tc.assessments)
			jobID := fix.folder.JobID
			ui, err := httpcontrol.New(httpcontrol.Configuration{
				Access:  security.AccessConfig{Mode: security.AuthDisabled, AllowedNetworks: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}},
				Catalog: fix.catalog, ArchiveWorkspace: publicationJobList{}, ArchiveWork: fix.work, Notifications: http.NotFoundHandler(), Version: "test",
			})
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodGet, "/api/v1/jobs/"+jobID+"/media", nil)
			req.RemoteAddr = "127.0.0.1:1234"
			response := httptest.NewRecorder()
			ui.ServeHTTP(response, req)
			var media struct{ Data []jobSpeechSource }
			if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &media) != nil || len(media.Data) != 2 || strings.Contains(response.Body.String(), `"speech_ranges"`) {
				t.Fatalf("job media: %d %s", response.Code, response.Body)
			}
			mcp := holdReviewMCPHandler(t, nil)
			mcp.work = fix.work
			mcp.archivists = fixtureArchivistRuntime{work: &archivistruntime.WorkReference{Kind: archivistruntime.WorkArchiveRun, WorkID: fix.selection.ArchiveRunID, Revision: 1}}
			read := func(tool, args string, data any) {
				t.Helper()
				r := mcpTestRequest(mcp, http.MethodPost, "/mcp/v1/call", archiveToolCall("EVIDENCE", tool, args), "secret")
				if r.Code != http.StatusOK || json.Unmarshal(r.Body.Bytes(), &struct {
					Data any `json:"data"`
				}{data}) != nil {
					t.Fatalf("%s: %d %s", tool, r.Code, r.Body)
				}
			}
			var packages struct {
				Outputs []publishedWorkVideo `json:"published_outputs"`
			}
			read(ToolWorkOutputsList, "{}", &packages)
			if len(packages.Outputs) != 2 {
				t.Fatal(packages)
			}
			var page jobSpeechPage
			read(ToolJobsGet, fmt.Sprintf(`{"job_id":%q,"view":"speech"}`, packages.Outputs[0].JobID), &page)
			if page.JobID != jobID || page.SourceCount != 2 || page.NextOffset != 0 || !reflect.DeepEqual(page.Sources, media.Data) {
				t.Fatalf("Archivist and Job media disagree: %+v / %+v", page, media)
			}
			raw, err := fix.destination.ReadFile("archive-catalog.csv")
			if err != nil {
				t.Fatal(err)
			}
			rows, err := csv.NewReader(bytes.NewReader(raw)).ReadAll()
			if err != nil || len(rows) != 3 {
				t.Fatal(rows, err)
			}
			seen := map[string]bool{}
			for _, out := range packages.Outputs {
				raw, err := fix.destination.ReadFile(out.RelativeMetadata)
				var doc archivebundle.Metadata
				if err != nil || json.Unmarshal(raw, &doc) != nil || len(doc.Sources) != 1 || doc.PackageID != out.ArchivePackageID {
					t.Fatal(out, string(raw), err)
				}
				source := doc.Sources[0]
				name := path.Base(source.RelativePath)
				if out.JobID != jobID || out.OriginalAssetID != source.OriginalAssetID || seen[name] || (name != recording && name != cut) {
					t.Fatal(out, name)
				}
				seen[name] = true
				matched := false
				_, sourceHash, err := fix.source.FileSHA256(source.RelativePath)
				if err != nil || sourceHash != source.Checksum {
					t.Fatal(source, err)
				}
				for _, s := range page.Sources {
					if s.OriginalAssetID != source.OriginalAssetID {
						continue
					}
					inspection, found, err := fix.catalog.FindInspection(t.Context(), s.InspectionID)
					want := tc.assessments[name]
					var summary *archivework.SpeechEvidence
					if want != nil {
						summary = &archivework.SpeechEvidence{SpeechAssessment: *want, SpeechRangeCount: len(want.SpeechRanges)}
						summary.SpeechRanges = nil
					}
					if err != nil || !found || s.RelativePath != source.RelativePath || s.Checksum != sourceHash ||
						inspection.OriginalChecksum != sourceHash || s.DurationMillis != source.DurationMillis ||
						(want != nil && s.InspectionID != source.InspectionID) ||
						!reflect.DeepEqual(s.Assessment, summary) || !reflect.DeepEqual(want, inspection.SpeechAssessment) ||
						!reflect.DeepEqual(want, source.SpeechAssessment) {
						t.Fatalf("source evidence: %s %+v, inspection %+v, package %+v, err %v", name, s, inspection, source, err)
					}
					matched = true
				}
				if !matched {
					t.Fatalf("package source absent from job %s", source.OriginalAssetID)
				}
				if want := tc.assessments[name]; want != nil {
					switch want.Decision {
					case mediaanalysis.SpeechSkip:
						if out.SubtitleState != "NOT_APPLICABLE" || out.SubtitleReason != want.Reason {
							t.Fatal(out)
						}
					case mediaanalysis.SpeechReview:
						if out.SubtitleState != "REVIEW_REQUIRED" || out.SubtitleReason != want.Reason {
							t.Fatal(out)
						}
					case mediaanalysis.SpeechTranscribe:
						if out.SubtitleState != "UNVERIFIED" || out.RelativeSubtitle != "" {
							t.Fatal(out)
						}
					}
				}
			}
		})
	}
}
