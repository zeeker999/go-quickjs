//go:build !quickjs_heaprecord

package main

import "errors"

func runRecordMode(benches []benchSpec, v8Dir, awfyDir, outDir string, v8Runs, splayRuns, havlakRuns int, interval uint64) error {
	return errors.New("record mode requires building with -tags quickjs_heaprecord")
}
