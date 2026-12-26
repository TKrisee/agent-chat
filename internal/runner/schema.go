package runner

import (
	"bytes"
	"encoding/json"
	"errors"
)

// outputSchema checks that a turn's schema is one bounded JSON object. The
// provider CLIs hold the final answer to it themselves.
func outputSchema(data []byte) ([]byte, error) {
	var schema map[string]any
	if len(data) == 0 || len(data) >= maxFrame || json.Unmarshal(data, &schema) != nil {
		return nil, errors.New("turn requires a bounded output schema")
	}
	// Claude gets it on its command line, which can't be long on Windows.
	var compact bytes.Buffer
	err := json.Compact(&compact, data)
	return compact.Bytes(), err
}

// ErrFinalSchema is the failed turn's detail when its final answer misses the schema.
var ErrFinalSchema = errors.New("final answer is missing or does not match the output schema")

// checkFinal rejects a final answer that isn't one JSON object. The app
// decodes it into its own types and checks the fields there.
func checkFinal(final string) error {
	var value map[string]any
	if json.Unmarshal([]byte(final), &value) != nil || value == nil {
		return ErrFinalSchema
	}
	return nil
}
