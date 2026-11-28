package repositorycheck

import (
	"encoding/json"
	"fmt"
	"os"
)

// Catalog describes the versioned requirement catalog.
type Catalog struct {
	Version      int           `json:"version"`
	Requirements []Requirement `json:"requirements"`
}

// Requirement links an observable rule to its design and test.
type Requirement struct {
	ID        string `json:"id"`
	Design    string `json:"design"`
	Statement string `json:"statement"`
	Given     string `json:"given"`
	When      string `json:"when"`
	Then      string `json:"then"`
	TestFile  string `json:"test_file"`
	TestName  string `json:"test_name"`
	Status    string `json:"status"`
	Level     string `json:"level"`
}

// ReadCatalog reads the shared schema. Each command validates the fields it needs.
func ReadCatalog(path string) (Catalog, error) {
	payload, err := os.ReadFile(path)
	if err != nil {
		return Catalog{}, fmt.Errorf("read requirement catalog: %w", err)
	}
	var entries Catalog
	if err := json.Unmarshal(payload, &entries); err != nil {
		return Catalog{}, fmt.Errorf("decode requirement catalog: %w", err)
	}
	return entries, nil
}
