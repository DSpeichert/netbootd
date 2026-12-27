package client

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode"

	"gopkg.in/yaml.v2"
)

// Clean drops control and format characters (C0, DEL, C1; bidi overrides
// and isolates, and other Unicode format characters; line and paragraph
// separators) from what the server, and through it a booting machine, sent,
// so that it can neither drive the terminal it is shown on nor reorder or
// hide what is shown, as discovery does for what it keeps.
func Clean(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029' {
			return -1
		}
		return r
	}, s)
}

// ErrNoID is DocumentID's error for a document without an id.
var ErrNoID = errors.New("the document has no id")

// DocumentID reads the id key of a manifest or profile document, YAML or
// (isJSON) JSON.
func DocumentID(body []byte, isJSON bool) (string, error) {
	var doc struct {
		ID string `yaml:"id" json:"id"`
	}
	var err error
	if isJSON {
		err = json.Unmarshal(body, &doc)
	} else {
		err = yaml.Unmarshal(body, &doc)
	}
	if err != nil {
		return "", fmt.Errorf("reading the ID: %w", err)
	}
	if doc.ID == "" {
		return "", ErrNoID
	}
	return doc.ID, nil
}
