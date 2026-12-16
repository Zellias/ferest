package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// handOver passes files to the copy that is already running.
func handOver(base, token string, paths []string) {
	if len(paths) == 0 {
		return
	}
	for i, p := range paths {
		if abs, err := filepath.Abs(p); err == nil {
			paths[i] = abs
		}
	}
	body, _ := json.Marshal(map[string]any{"paths": paths})
	req, err := http.NewRequest("POST", base+"/api/share", strings.NewReader(string(body)))
	if err != nil {
		return
	}
	req.Header.Set("X-Token", token)
	if res, err := (&http.Client{Timeout: 30 * time.Second}).Do(req); err == nil {
		res.Body.Close()
	} else {
		os.Stderr.WriteString("could not pass the files on: " + err.Error() + "\n")
	}
}
