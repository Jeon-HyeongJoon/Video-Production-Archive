// Package policies embeds the shipped classification document in the executable.
package policies

import _ "embed"

//go:embed classification-v4.yaml
var classificationV4 string

func ClassificationV4() string { return classificationV4 }
