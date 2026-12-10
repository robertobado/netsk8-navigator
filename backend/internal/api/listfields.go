package api

import (
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/itchyny/gojq"
)

const maxListFields = 20

// fieldPicker evaluates the ?field= paths a list request carries — jq paths
// like .spec.csi.volumeHandle — against each full object the list handler
// already fetched, so a column the summary row doesn't carry costs no extra
// get per item. A nil picker (no ?field=) picks nothing.
type fieldPicker struct {
	paths []string
	codes []*gojq.Code
}

func fieldPickerFromQuery(r *http.Request) (*fieldPicker, error) {
	paths := r.URL.Query()["field"]
	if len(paths) == 0 {
		return nil, nil
	}
	if len(paths) > maxListFields {
		return nil, fmt.Errorf("at most %d fields per list", maxListFields)
	}
	p := &fieldPicker{paths: paths}
	for _, path := range paths {
		q, err := gojq.Parse(path)
		if err != nil {
			return nil, fmt.Errorf("field %q is not a jq path: %w", path, err)
		}
		code, err := gojq.Compile(q)
		if err != nil {
			return nil, fmt.Errorf("field %q is not a jq path: %w", path, err)
		}
		p.codes = append(p.codes, code)
	}
	return p, nil
}

// pick returns {path: value} for obj (any JSON-marshalable object). A path
// with no output is null, one output is the value, several are an array —
// so .spec.containers[].image reads as the list of images. An error (e.g.
// indexing a string) is reported in place rather than failing the list.
func (p *fieldPicker) pick(obj any) map[string]any {
	if p == nil {
		return nil
	}
	// gojq only takes JSON-native values; unstructured objects carry int64.
	var input any
	if b, err := json.Marshal(obj); err == nil {
		_ = json.Unmarshal(b, &input)
	}
	out := make(map[string]any, len(p.paths))
	for i, code := range p.codes {
		var vals []any
		iter := code.Run(input)
		for {
			v, ok := iter.Next()
			if !ok {
				break
			}
			if err, isErr := v.(error); isErr {
				vals = []any{map[string]string{"error": err.Error()}}
				break
			}
			vals = append(vals, v)
		}
		switch len(vals) {
		case 0:
			out[p.paths[i]] = nil
		case 1:
			out[p.paths[i]] = vals[0]
		default:
			out[p.paths[i]] = vals
		}
	}
	return out
}

// withFields returns row with a "fields" member holding picked — the row
// itself when nothing was picked, so a request without ?field= is unchanged.
func withFields(row any, picked map[string]any) any {
	if picked == nil {
		return row
	}
	b, err := json.Marshal(row)
	if err != nil {
		return row
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return row
	}
	m["fields"] = picked
	return m
}
