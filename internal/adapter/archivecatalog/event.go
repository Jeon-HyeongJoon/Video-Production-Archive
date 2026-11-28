package archivecatalog

import (
	"errors"

	"videoarchive/internal/adapter/archivebundle"
)

func (r *Reconciler) eventRows(dir string) ([]PackageRow, error) {
	channels, invalid := archivebundle.InspectEventFolder(r.root, dir)
	var rows []PackageRow
	for _, channel := range channels {
		row, err := PackageRowFrom(channel.Metadata, channel.Package)
		if err != nil {
			invalid = errors.Join(invalid, err)
			continue
		}
		rows = append(rows, row)
	}
	return rows, invalid
}
