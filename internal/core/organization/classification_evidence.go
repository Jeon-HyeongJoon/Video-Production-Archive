package organization

import (
	"path"
	"slices"
	"strings"

	"videoarchive/internal/core/vocabulary"
)

const ContextPolicyVersion uint32 = 3
const DrivePolicyVersion uint32 = 4

type ClassificationEvidence struct {
	State         string         `json:"state"`
	PolicyVersion uint32         `json:"policy_version,omitempty"`
	Files         []FileEvidence `json:"files,omitempty"`
}

type FileEvidence struct {
	RelativePath string   `json:"relative_path"`
	ReasonCode   string   `json:"reason_code"`
	Basis        []string `json:"basis"`
	NextCheck    string   `json:"next_check"`
}

func (d *OrganizationDecision) recordHold(context EventContext, inputs []Input, rules *ClassificationRules) {
	if d.Disposition != vocabulary.OrganizationHold || len(d.HoldReasons) == 0 {
		return
	}
	d.EventPreview = nil
	record := &ClassificationEvidence{State: "RECORDED", PolicyVersion: d.PolicyVersion}
	if len(d.Inputs) > 0 {
		inputs = d.Inputs
	}
	noiseKind := NoiseCandidateKind(d.Folder, d.SourceRole)
	folder := folderKey(d.Folder)
	var folderSource, folderRecording string
	if rules != nil {
		folderSource, folderRecording = rules.vj.match(folder), rules.recordingClue(folder)
	}
	for _, v := range inputs {
		if !safeRelative(v.RelativePath) {
			continue
		}
		f := FileEvidence{RelativePath: v.RelativePath, ReasonCode: string(d.HoldReasons[0]), NextCheck: "CHECK_EVENT_AND_ROLE", Basis: []string{d.Folder}}
		if v.Inspection.ID != "" {
			f.Basis = append(f.Basis, v.Inspection.ID)
		}
		if d.SourceRole != nil {
			f.Basis = append(f.Basis, d.SourceRole.Basis)
		}
		name := strings.ToLower(path.Base(v.RelativePath))
		var source, recording, holdClue string
		if rules != nil {
			source, recording, holdClue = rules.vj.match(name), rules.recordingClue(name), rules.holdClue(folder, name)
			if holdClue != "" {
				f.Basis = append(f.Basis, holdClue)
			}
		}
		switch {
		case d.HoldReasons[0] == vocabulary.OrganizationHoldMissingInspection:
			f.NextCheck = "CHECK_INSPECTION"
		case context.ListingChanged:
			f.ReasonCode = "LISTING_CHANGED"
			f.NextCheck = "RESCAN_AND_COMPARE_CARD_LIST"
			f.Basis = append(f.Basis, context.ListingDigest)
		case len(context.ConflictingEventFolders) > 0:
			f.ReasonCode = "EVENT_CONFLICT"
			f.NextCheck = "CHECK_EVENT_OWNERSHIP"
			f.Basis = append(f.Basis, context.ConflictingEventFolders...)
		case len(context.OverlappingPositionFolders) > 0:
			f.ReasonCode = "POSITION_OVERLAP"
			f.NextCheck = "CHECK_CHANNEL_COVERAGE"
			f.Basis = append(f.Basis, context.OverlappingPositionFolders...)
		case context.EditorialWitness != "":
			f.ReasonCode = "EDITORIAL_INPUT"
			f.NextCheck = "CHECK_ORIGINAL_SOURCE"
			f.Basis = append(f.Basis, context.EditorialWitness)
		case v.MatchedOriginal != "":
			f.ReasonCode = "MATCHED_PROXY"
			f.NextCheck = "REVIEW_MATCHED_ORIGINAL"
			f.Basis = append(f.Basis, v.MatchedOriginal)
		case noiseKind == "PROJECT_RENDER_CACHE":
			f.ReasonCode, f.NextCheck = "PROJECT_RENDER_CACHE", "CHECK_PROJECT_ORIGINAL"
		case noiseKind == "CAMERA_PROXY":
			f.ReasonCode = "UNPAIRED_PROXY"
			f.NextCheck = "FIND_CARD_ORIGINAL"
		case source != "" && recording != "":
			f.ReasonCode, f.NextCheck = "FILENAME_ROLE_CONFLICT", "CHECK_SOURCE_OR_RECORDING"
			f.Basis = append(f.Basis, "VJ: "+source, "녹화: "+recording)
		case (source != "" && (folderRecording != "" || len(context.ChannelFolders) > 0)) || (recording != "" && folderSource != ""):
			f.ReasonCode, f.NextCheck = "FOLDER_FILE_ROLE_CONFLICT", "CHECK_SOURCE_OR_RECORDING"
			f.Basis = append(f.Basis, context.ChannelFolders...)
			f.Basis = append(f.Basis, explicitRoleBasis("VJ", folderSource, source))
			if folderRecording != "" || recording != "" {
				f.Basis = append(f.Basis, explicitRoleBasis("녹화", folderRecording, recording))
			}
		case folderSource != "" && folderRecording != "":
			f.ReasonCode, f.NextCheck = "FOLDER_ROLE_CONFLICT", "CHECK_SOURCE_OR_RECORDING"
			f.Basis = append(f.Basis, "VJ: "+folderSource, "녹화: "+folderRecording)
		case holdClue != "" && shippedRules.holdClue(folder, name) == "":
			f.ReasonCode, f.NextCheck = "POLICY_HOLD_CLUE", "CHECK_ORIGINAL_SOURCE"
		case context.InputRevision != 0 && context.EventFolder == "":
			f.ReasonCode = "EVENT_UNKNOWN"
			f.NextCheck = "CHECK_EVENT_OWNERSHIP"
		case d.HoldReasons[0] == vocabulary.OrganizationHoldIncompatibleSequence:
			f.NextCheck = "CHECK_STREAM_COMPATIBILITY"
		case d.HoldReasons[0] == vocabulary.OrganizationHoldNonconsecutiveSequence || (d.SourceRole != nil && d.SourceRole.Role == RoleSource):
			f.NextCheck = "CHECK_SEQUENCE_AND_CARD_LIST"
		case d.SourceRole != nil && d.SourceRole.Role == RoleRecording:
			f.NextCheck = "CHECK_CHANNEL_AND_SPLITS"
		}
		record.Files = append(record.Files, f)
	}
	slices.SortFunc(record.Files, func(a, b FileEvidence) int { return strings.Compare(a.RelativePath, b.RelativePath) })
	d.ClassificationEvidence = record
}

func corroboratedPosition(folder string, ctx EventContext, inputs []Input, rules *ClassificationRules) bool {
	pos, parent := positionBranch(folder, ctx.EventFolder)
	if pos == "" || len(inputs) != 1 {
		return false
	}
	var hint string
	if rules == nil {
		hint = SourceMetadataHint(folder, inputs[0].Inspection)
	} else {
		hint = rules.SourceMetadataHint(folder, inputs[0].Inspection)
	}
	if hint != LongRecordingHint {
		return false
	}
	for _, p := range ctx.ChannelFolders {
		name, otherParent := programBranch(p, ctx.EventFolder)
		if name != "" && otherParent == parent && p != folder && !editorialPathForRules(p, rules) {
			if rules == nil {
				return true
			}
			role := rules.AssessSourceRole(p, nil)
			if role.Role == RoleRecording && role.Strength == roleExplicit {
				return true
			}
		}
	}
	return false
}
