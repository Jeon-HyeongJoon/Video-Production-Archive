package organization

import (
	"crypto/sha256"
	"encoding/hex"
	"path"
	"strings"

	"videoarchive/internal/core/archive"
	"videoarchive/internal/core/vocabulary"
)

// OccasionPlacement fixes the archive namespace at selection time. Neither a
// later scan nor which sibling Jobs finish first participates in its identity.
type OccasionPlacement struct {
	ID        string
	Directory string
	Channel   string
}

func placementDigest(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:10])
}

func placementName(label, digest string) string {
	// Leave room for the identity and sidecar extensions even on filesystems
	// with a 255-byte component limit and four-byte Unicode labels.
	name := []rune(archive.SafeWindowsFileStem(label))
	if len(name) > 40 {
		name = name[:40]
	}
	result := string(name) + "__" + digest
	// Windows also reserves device names followed by a dot (CON.edit.mov).
	first, _, _ := strings.Cut(result, ".")
	if first != archive.SafeWindowsFileStem(first) {
		return "_" + result
	}
	return result
}

func newPlacement(volumeID, anchor, channel string) *OccasionPlacement {
	id := placementDigest(volumeID, anchor)
	return &OccasionPlacement{ID: "OCC-" + id, Directory: placementName(path.Base(anchor), id), Channel: channel}
}

// Output returns the same direct children for inventory previews, decisions
// and Worker targets. An empty source selects a compiled sequence.
func (p OccasionPlacement) Output(folder, source string) EventPreview {
	label, key := p.Channel, folder
	if source == "" {
		label = "VJ-소스컷"
	} else {
		key = source
		name := path.Base(source)
		name = strings.TrimSuffix(name, path.Ext(name))
		if label == "" {
			label = name
		} else if label == "VJ-소스컷" {
			label += "-" + name
		}
	}
	stem := placementName(label, placementDigest(p.ID, key))
	return EventPreview{Directory: p.Directory, Video: stem + ".mp4", Metadata: stem + ".json", Subtitle: stem + ".srt"}
}

type OccasionOutput struct {
	EventPreview
	OriginalAssetID string `json:"original_asset_id,omitempty"`
}

func (d OrganizationDecision) OccasionOutputs() []OccasionOutput {
	if d.Placement == nil || d.Disposition == vocabulary.OrganizationHold || d.Disposition == vocabulary.OrganizationExcludeFromRun {
		return nil
	}
	if d.Disposition == vocabulary.OrganizationCompileSourceSequence {
		return []OccasionOutput{{EventPreview: d.Placement.Output(d.Folder, "")}}
	}
	outputs := make([]OccasionOutput, 0, len(d.Inputs))
	for _, input := range d.Inputs {
		outputs = append(outputs, OccasionOutput{EventPreview: d.Placement.Output(d.Folder, input.RelativePath), OriginalAssetID: input.OriginalAssetID})
	}
	return outputs
}

func (d *OrganizationDecision) pinPlacement(placement *OccasionPlacement) {
	if placement == nil {
		return
	}
	p := *placement
	d.Placement = &p
	d.EventPreview = nil
	if outputs := d.OccasionOutputs(); len(outputs) > 0 {
		d.EventPreview = &outputs[0].EventPreview
	}
}
