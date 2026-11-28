package organization

import (
	"path"
	"regexp"
	"strings"

	"videoarchive/internal/core/mediaanalysis"
)

// SourceRoleEvidence describes a directory listing. It never grants permission
// to render or discard a file.
type SourceRoleEvidence struct {
	Role            string `json:"role"`
	Strength        string `json:"strength"`
	Basis           string `json:"basis"`
	MatchedProxies  int    `json:"matched_proxies,omitempty"`
	UnpairedProxies int    `json:"unpaired_proxies,omitempty"`
}

const (
	roleUnknown       = "UNKNOWN"
	ShortCameraHint   = "SHORT_HIGH_BITRATE_CAMERA_CANDIDATE"
	LongRecordingHint = "LONG_HD_WITH_AUDIO"
	RoleSource        = "VJ_SOURCE"
	RoleRecording     = "RECORDING"
	RoleProxy         = "CAMERA_PROXY"
	RoleEditorial     = "EDITORIAL_OR_REFERENCE"
	RoleUnresolved    = "UNRESOLVED"
	roleExplicit      = "EXPLICIT"
	roleSuggested     = "SUGGESTED"
)

var (
	recordLabel   = regexp.MustCompile(`(^|[^a-z])(pgm|cln)([^a-z]|$)|클린본|[-_]녹[-_]|풀[ ]*(녹화|영상)|전체[ ]*녹화|갤러리녹화`)
	sourceLabel   = regexp.MustCompile(`(^|[^a-z])vj([^a-z]|$)|소스[ ]*(촬영|컷)`)
	fixedCamera   = regexp.MustCompile(`고정[ ]*캠|천장[ ]*(캠|[0-9]+번)|메인[ ]*캠|측면[ ]*캠|우측카메라|(^|/)[123]번[ ]*캠(/|$)|(^|[_/])(main|c[123])(/|$)`)
	editedLabel   = regexp.MustCompile(`ok[ ]*(컷|cut)|셀렉|셀랙|샐랙|샐렉|보고용|요약본|색보정|하이라이트|타이틀|컷[ ]*편집|수정본`)
	rawCameraName = regexp.MustCompile(`^(c|clip|h[0-9]{2}a|dji_|img_|[0-9]+a_|v[0-9]+_|cbh_)[0-9]+\.(mp4|mov|mxf|mts)$`)
	cardDirectory = regexp.MustCompile(`(^|/)((m4root|xdroot)/clip|bdmv/stream|[0-9]{3}eos[a-z0-9]*)$`)
	subFile       = regexp.MustCompile(`^(c[0-9]+)s[0-9]{2}\.mp4$`)
)

func folderKey(folder string) string { return strings.ToLower(strings.ReplaceAll(folder, "\\", "/")) }

func CameraProxyDirectory(folder string) bool {
	p := "/" + folderKey(folder)
	return strings.HasSuffix(p, "/m4root/sub")
}

func proxyOriginalPath(relative string) string {
	folder, name := path.Split(folderKey(relative))
	folder = strings.TrimSuffix(folder, "/")
	m := subFile.FindStringSubmatch(name)
	if !CameraProxyDirectory(folder) || m == nil {
		return ""
	}
	return path.Join(path.Dir(folder), "clip", m[1]+".mp4")
}

// CameraOriginalIndex contains only primary directory entries from one volume
// and one observation. Case-colliding entries cannot establish a unique match.
type CameraOriginalIndex map[string]originalEntry
type originalEntry struct {
	path string
	size uint64
}

func (index CameraOriginalIndex) Observe(relative string, size uint64) {
	key := folderKey(relative)
	if !strings.HasSuffix("/"+path.Dir(key), "/m4root/clip") {
		return
	}
	if _, exists := index[key]; exists {
		index[key] = originalEntry{}
		return
	}
	index[key] = originalEntry{relative, size}
}

func (index CameraOriginalIndex) Match(relative string, size uint64) string {
	original := index[proxyOriginalPath(relative)]
	if size > 0 && size < original.size {
		return original.path
	}
	return ""
}

// AssessSourceRole evaluates the directory and its directly listed video files.
func AssessSourceRole(folder string, names []string) SourceRoleEvidence {
	return assessSourceRole(folder, names, nil)
}

// AssessSourceRole describes a listing using the same v4 clues as Classify.
func (r *ClassificationRules) AssessSourceRole(folder string, names []string) SourceRoleEvidence {
	return assessSourceRole(folder, names, r.effective())
}

func assessSourceRole(folder string, names []string, rules *ClassificationRules) SourceRoleEvidence {
	p := folderKey(folder)
	parts := strings.Split(p, "/")
	last := parts[len(parts)-1]
	seg := map[string]bool{}
	formatGroup := false
	for _, s := range parts {
		seg[strings.Trim(s, " -_#().[]")] = true
		formatGroup = formatGroup || strings.HasPrefix(s, "영상_") || s == "디렉터리 완전한 파일"
	}
	evidence := func(role, strength, basis string) SourceRoleEvidence {
		if rules != nil {
			var clue string
			switch role {
			case RoleSource:
				clue = rules.vj.match(p)
			case RoleRecording:
				clue = rules.recordingClue(p)
			}
			if clue != "" {
				basis += " (폴더 단서 " + clue + ")"
			}
		}
		return SourceRoleEvidence{Role: role, Strength: strength, Basis: basis}
	}
	if CameraProxyDirectory(p) {
		return evidence(RoleProxy, "REVIEW", "카메라 SUB 경로, 동일 카드의 CLIP 원본 대조 필요")
	}
	if formatGroup {
		return evidence(RoleUnresolved, "REVIEW", "형식별 묶음·일반 폴더명으로 행사와 컷 순서 미확인")
	}
	editorial := strings.Contains(p, "참고자료") || strings.Contains(p, "(footage)") || strings.Contains(p, ". 서류")
	folderReviewEnabled := rules == nil || rules.holdFolder.match(p) != ""
	editorial = editorial && folderReviewEnabled
	if seg["output"] || seg["렌더링"] || seg["자료"] || seg["서류"] || editorial || strings.Contains(p, ".fcpbundle/") {
		return evidence(RoleEditorial, roleExplicit, "편집 출력·프로젝트·참고자료 경로")
	}
	allCamera := len(names) > 0
	anyEdited := false
	allRecorded := len(names) > 0
	for _, name := range names {
		s := strings.ToLower(name)
		var lost, camera, edited, recorded bool
		if rules != nil {
			lost, camera, edited = rules.lostFilename.match(s) != "", rules.cameraFilename.match(s) != "", rules.hold.match(s) != ""
			recorded = rules.recordedInputFilename.match(s) != ""
		} else {
			lost, camera, edited = strings.HasPrefix(s, "파일명 손실된 파일"), rawCameraName.MatchString(s), editedLabel.MatchString(s)
			recorded = strings.Contains(s, "녹화") || strings.Contains(s, "screen_recording")
		}
		if lost {
			return evidence(RoleUnresolved, "REVIEW", "파일명에 손실 표기, 행사와 컷 순서 미확인")
		}
		allCamera = allCamera && camera
		anyEdited = anyEdited || edited
		allRecorded = allRecorded && recorded
	}
	var source, recording, channelHere, editedPath, editedLast, cameraPath bool
	special := folderReviewEnabled && (strings.Contains(p, "리허설") || strings.Contains(p, "타임랩스") || strings.Contains(p, "인터벌"))
	if rules != nil {
		// A general recording name can identify a file without corroborating
		// a fixed camera's channel in the listing.
		source, recording = rules.vj.match(p) != "", rules.recordingChannel.match(p) != ""
		channelHere = rules.recordingChannel.match(last) != "" && !strings.Contains(last, "편집")
		for _, part := range parts {
			if programLabel(part) != "" && rules.recordingChannel.match(part) != "" {
				channelHere = true
			}
		}
		editedPath, editedLast = rules.hold.match(p) != "", rules.hold.match(last) != ""
		cameraPath = rules.captureFolder.match(p) != "" || rules.cameraFolder.match(p) != ""
	} else {
		source, recording = sourceLabel.MatchString(p), recordLabel.MatchString(p)
		channelHere = (recordLabel.MatchString(last) && !strings.Contains(last, "편집")) || seg["pgm"] || seg["cln"] || seg["클린본"]
		editedPath, editedLast = editedLabel.MatchString(p), editedLabel.MatchString(last)
		cameraPath = seg["origin"] || seg["원본"] || strings.Contains(p, "촬영물") || strings.Contains(p, "드론촬영")
	}
	fixed := fixedCamera.MatchString(p) || seg["aja"]
	card := cardDirectory.MatchString(p)
	rawContext := (seg["origin"] || seg["원본"] || card || source) && allCamera && len(names) >= 2
	if editedLast || ((editedPath || anyEdited) && !rawContext) {
		return evidence(RoleEditorial, roleSuggested, "선별·편집 표기, 원본과 별도 확인")
	}
	if special || (source && (recording || fixed)) {
		return evidence(RoleUnresolved, "REVIEW", "리허설·특수 촬영 또는 소스와 녹화 역할 충돌")
	}
	if source && rawContext {
		return evidence(RoleSource, roleExplicit, "VJ·소스촬영 경로와 카메라 원본 파일명")
	}
	if source {
		return evidence(RoleSource, roleSuggested, "VJ·소스촬영 표기, 개별 원본 여부 확인")
	}
	if recording {
		if channelHere {
			return evidence(RoleRecording, roleExplicit, "PGM·CLN·클린본 또는 녹화 역할 표기")
		}
		return evidence(RoleRecording, roleSuggested, "상위 녹화 표기, 해당 채널·편집 여부 확인")
	}
	if fixed {
		return evidence(RoleRecording, roleSuggested, "고정·메인·측면 카메라 또는 AJA, 채널·분할 확인")
	}
	if len(names) >= 2 && allCamera && (card || cameraPath) {
		return evidence(RoleSource, roleSuggested, "카메라 파일명과 촬영 경로, 연속 녹화 분할 여부 확인")
	}
	if seg["source"] && allRecorded {
		return evidence(RoleRecording, roleSuggested, "편집 입력 파일명의 녹화 표기")
	}
	if (folderReviewEnabled && (seg["편집"] || strings.Contains(p, ". 편집") || strings.Contains(p, "편집컴"))) || (len(parts) > 1 && seg["source"]) {
		return evidence(RoleEditorial, roleSuggested, "편집 작업 트리 또는 편집 입력 경로")
	}
	capture := rules == nil && strings.Contains(p, "촬영물")
	if rules != nil {
		capture = rules.captureFolder.match(p) != ""
	}
	if capture || card {
		return evidence(RoleUnresolved, "REVIEW", "행사명·카드 경로만으로 촬영 역할 미확인")
	}
	return evidence(RoleUnresolved, roleUnknown, "명시적 폴더 역할 없음")
}

func (r *ClassificationRules) holdClue(folder, name string) string {
	if clue := r.holdFolder.match(folder); clue != "" {
		return "clues.hold_folder: " + clue
	}
	if clue := r.hold.match(folder); clue != "" {
		return "clues.hold: " + clue
	}
	if clue := r.hold.match(name); clue != "" {
		return "clues.hold: " + clue
	}
	return ""
}

// SourceMetadataHint is a review cue for one inspected asset, independent of the
// ordering and identity evidence a folder needs for automatic processing.
func SourceMetadataHint(folder string, inspection mediaanalysis.MediaInspection) string {
	// These are the historical v2/v3 thresholds, independent of the v4 file.
	return sourceMetadataHint(folder, inspection, classificationThresholds{
		ShortClipMaxMS: 180000, CameraMinWidthPX: 1920, CameraMinHeightPX: 1080, CameraMinVideoBPS: 25000000,
		LongRecordingMinMS: 1200000, PositionMinWidthPX: 1280, PositionMinHeightPX: 720,
	})
}

func (r *ClassificationRules) SourceMetadataHint(folder string, inspection mediaanalysis.MediaInspection) string {
	return sourceMetadataHint(folder, inspection, r.effective().thresholds)
}

func sourceMetadataHint(folder string, inspection mediaanalysis.MediaInspection, t classificationThresholds) string {
	if CameraProxyDirectory(folder) {
		return ""
	}
	v := primaryVideo(inspection)
	if v == nil || inspection.DurationMillis <= 0 || v.Width <= 0 || v.Height <= 0 {
		return ""
	}
	if v.Width >= t.PositionMinWidthPX && v.Height >= t.PositionMinHeightPX && inspection.DurationMillis >= t.LongRecordingMinMS && len(inspection.AudioStreams) > 0 {
		return LongRecordingHint
	}
	if v.Width >= t.CameraMinWidthPX && v.Height >= t.CameraMinHeightPX && inspection.DurationMillis <= t.ShortClipMaxMS && v.BitRate >= t.CameraMinVideoBPS {
		return ShortCameraHint
	}
	return ""
}
