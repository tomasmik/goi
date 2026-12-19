package captureapi

import (
	"strings"
	"testing"
)

func TestDecodeOneObject(t *testing.T) {
	tests := []struct {
		body string
		ok   bool
	}{
		{`{"text":"日本"}`, true},
		{` {"text":"日本"} `, true},
		{`null`, false},
		{`[]`, false},
		{`{"text":"a"}{"text":"b"}`, false},
		{`{"text":"a","extra":1}`, false},
		{`{"text":`, false},
	}
	for _, test := range tests {
		var request translationRequest
		err := decodeOneObject(strings.NewReader(test.body), &request)
		if (err == nil) != test.ok {
			t.Errorf("decodeOneObject(%s) error = %v, want ok %v", test.body, err, test.ok)
		}
	}
}
