package room

import (
	_ "embed"
	"strings"
)

// first-names.txt comes from the US Social Security Administration's public baby name data.
//
//go:embed first-names.txt
var firstNames string

// FirstNames are the names Dyna picks from for a new session.
var FirstNames = strings.Fields(firstNames)
