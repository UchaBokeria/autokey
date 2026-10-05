package cmd

import (
	"encoding/json"
	"fmt"
	"os"
)

// outputFile is the global --output/-o flag: when set, command payloads go
// to this file (0600 — payloads may hold keys) instead of stdout.
// Human logs always stay on stderr, so stdout remains pipe-clean for
// jq/awk either way.
var outputFile string

// emitJSON marshals v with indent. Identical stdout bytes to the old
// fmt.Println(string(raw)) path when --output is empty.
func emitJSON(v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return emitRaw(string(raw) + "\n")
}

// emitText prints a human line (stdout). With --output it lands in the file.
func emitText(format string, args ...any) error {
	return emitRaw(fmt.Sprintf(format+"\n", args...))
}

func emitRaw(s string) error {
	if outputFile == "" {
		fmt.Print(s)
		return nil
	}
	return os.WriteFile(outputFile, []byte(s), 0o600)
}
