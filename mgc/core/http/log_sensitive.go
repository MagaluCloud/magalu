package http

import (
	"encoding/json"
	"fmt"
	"os"
	"sync"
)

type LogSensitive string

const logSensitiveEnvVar = "MGC_LOG_SENSITIVE"

var shouldLogSensitive = sync.OnceValue(func() bool {
	return os.Getenv(logSensitiveEnvVar) == "1"
})

func (s LogSensitive) MarshalJSON() ([]byte, error) {
	var text string
	if shouldLogSensitive() {
		text = string(s)
	} else {
		text = fmt.Sprintf("[REDACTED %d CHARS]", len(s))
	}

	return json.Marshal(text)
}
