package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"rizzbase/engine/core"
	"rizzbase/engine/storage"
)

const (
	benchmarkPassphrase = "rizzbase-paged-benchmark-only"
	benchmarkLobbyID    = "lobby-benchmark"
	benchmarkYapCount   = 131_072
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) < 2 {
		return errors.New("usage: paged-benchmark create <path.rizz> [MiB] | query <path.rizz> [runs] | open|update|export <path.rizz> [runs]")
	}
	switch args[0] {
	case "create":
		sizeMiB := 512
		if len(args) > 2 {
			parsed, err := strconv.Atoi(args[2])
			if err != nil || parsed <= 0 {
				return errors.New("MiB must be a positive integer")
			}
			sizeMiB = parsed
		}
		return createFixture(args[1], sizeMiB)
	case "query":
		runs := 20
		if len(args) > 2 {
			parsed, err := strconv.Atoi(args[2])
			if err != nil || parsed < 2 {
				return errors.New("runs must be an integer of at least 2")
			}
			runs = parsed
		}
		return queryFixture(args[1], runs)
	case "open", "update", "export":
		runs := 3
		if len(args) > 2 {
			parsed, err := strconv.Atoi(args[2])
			if err != nil || parsed < 1 {
				return errors.New("runs must be a positive integer")
			}
			runs = parsed
		}
		return operationFixture(args[0], args[1], runs)
	default:
		return errors.New("operation must be create, query, open, update, or export")
	}
}

func createFixture(path string, sizeMiB int) error {
	if sizeMiB > 4096 {
		return errors.New("fixture size cannot exceed 4096 MiB")
	}
	targetSize := sizeMiB << 20
	payloadSize := targetSize/benchmarkYapCount - 128
	if payloadSize < 0 {
		return errors.New("fixture size is too small for the benchmark Yap count")
	}
	data, err := marshalFixture(payloadSize, 0)
	if err != nil {
		return err
	}
	payloadSize += (targetSize - len(data)) / benchmarkYapCount
	clear(data)
	data, err = marshalFixture(payloadSize, 0)
	if err != nil {
		return err
	}
	difference := targetSize - len(data)
	if difference != 0 {
		if payloadSize+difference < 0 {
			clear(data)
			return errors.New("could not size the benchmark fixture")
		}
		clear(data)
		data, err = marshalFixture(payloadSize, difference)
		if err != nil {
			return err
		}
	}
	defer clear(data)
	if len(data) != targetSize {
		return fmt.Errorf("fixture size is %d bytes; target is %d", len(data), targetSize)
	}
	if err := storage.CreatePaged(path, benchmarkPassphrase, data); err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]any{
		"operation":  "create",
		"path":       path,
		"plainBytes": len(data),
		"yaps":       benchmarkYapCount,
		"lobbyId":    benchmarkLobbyID,
	})
}

func marshalFixture(payloadSize, firstPayloadExtra int) ([]byte, error) {
	payload := strings.Repeat("x", payloadSize)
	firstPayload := payload
	if firstPayloadExtra != 0 {
		firstPayload = strings.Repeat("x", payloadSize+firstPayloadExtra)
	}
	yaps := make(map[string]json.RawMessage, benchmarkYapCount)
	for index := 0; index < benchmarkYapCount; index++ {
		recordPayload := payload
		if index == 0 {
			recordPayload = firstPayload
		}
		data := make([]byte, 0, payloadSize+64)
		data = append(data, `{"active":true,"payload":"`...)
		data = append(data, recordPayload...)
		data = append(data, `","score":`...)
		data = strconv.AppendInt(data, int64(index), 10)
		data = append(data, '}')
		yaps[fmt.Sprintf("yap-%08d", index)] = data
	}
	project := core.Project{
		Version:   1,
		Name:      "Paged query benchmark",
		CreatedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		Lobbies: map[string]core.Lobby{
			benchmarkLobbyID: {
				ID:        benchmarkLobbyID,
				Name:      "Benchmark Lobby",
				CreatedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
				Yaps:      yaps,
			},
		},
	}
	return json.Marshal(project)
}

func queryFixture(path string, runs int) error {
	limit := 100
	options := core.QueryOptions{
		Where:   []core.Filter{{Field: "active", Operator: "==", Value: json.RawMessage("true")}},
		OrderBy: &core.OrderBy{Field: "score", Direction: "desc"},
		Limit:   &limit,
	}
	durations := make([]time.Duration, 0, runs)
	resultCount := 0
	for run := 0; run < runs; run++ {
		start := time.Now()
		page, err := core.QueryYapPage(path, benchmarkPassphrase, benchmarkLobbyID, options)
		durations = append(durations, time.Since(start))
		if err != nil {
			return fmt.Errorf("query run %d: %w", run+1, err)
		}
		if len(page.Yaps) != limit {
			return fmt.Errorf("query run %d returned %d Yaps, want %d", run+1, len(page.Yaps), limit)
		}
		resultCount = len(page.Yaps)
	}
	sort.Slice(durations, func(i, j int) bool { return durations[i] < durations[j] })
	p95 := durations[(95*len(durations)+99)/100-1]
	peakRSS, err := peakResidentBytes()
	if err != nil {
		return err
	}
	report := map[string]any{
		"operation":    "query",
		"runs":         runs,
		"p95Ms":        float64(p95.Microseconds()) / 1000,
		"peakRssBytes": peakRSS,
		"resultCount":  resultCount,
		"cpuCount":     runtime.NumCPU(),
		"latencyPass":  p95 <= 5*time.Second,
		"memoryPass":   peakRSS > 0 && peakRSS <= 128<<20,
	}
	if err := json.NewEncoder(os.Stdout).Encode(report); err != nil {
		return err
	}
	if p95 > 5*time.Second || peakRSS == 0 || peakRSS > 128<<20 {
		return errors.New("paged query did not meet the 5-second / 128-MiB provisional gate")
	}
	return nil
}

func operationFixture(operation, path string, runs int) error {
	durations := make([]time.Duration, 0, runs)
	for run := 0; run < runs; run++ {
		start := time.Now()
		switch operation {
		case "open":
			project, err := core.OpenProject(path, benchmarkPassphrase)
			durations = append(durations, time.Since(start))
			if err != nil {
				return fmt.Errorf("open run %d: %w", run+1, err)
			}
			clearBenchmarkProject(project)
		case "update":
			err := core.UpdateYap(path, benchmarkPassphrase, benchmarkLobbyID, "yap-00000000",
				map[string]any{"active": true, "payload": "x", "score": 0})
			durations = append(durations, time.Since(start))
			if err != nil {
				return fmt.Errorf("update run %d: %w", run+1, err)
			}
		case "export":
			if err := exportFixture(path); err != nil {
				durations = append(durations, time.Since(start))
				return fmt.Errorf("export run %d: %w", run+1, err)
			}
			durations = append(durations, time.Since(start))
		}
		runtime.GC()
	}
	sort.Slice(durations, func(i, j int) bool { return durations[i] < durations[j] })
	peakRSS, err := peakResidentBytes()
	if err != nil {
		return err
	}
	report := map[string]any{
		"operation":    operation,
		"runs":         runs,
		"p50Ms":        float64(durations[(len(durations)-1)/2].Microseconds()) / 1000,
		"p95Ms":        float64(durations[(95*len(durations)+99)/100-1].Microseconds()) / 1000,
		"peakRssBytes": peakRSS,
		"cpuCount":     runtime.NumCPU(),
		"measurement":  "engine core; warm sequential runs; no SDK process startup",
	}
	return json.NewEncoder(os.Stdout).Encode(report)
}

func clearBenchmarkProject(project *core.Project) {
	if project == nil {
		return
	}
	for _, lobby := range project.Lobbies {
		for _, data := range lobby.Yaps {
			clear(data)
		}
	}
	for _, event := range project.Events {
		clear(event.Data)
	}
}

func exportFixture(path string) (result error) {
	project, err := core.OpenProject(path, benchmarkPassphrase)
	if err != nil {
		return err
	}
	defer clearBenchmarkProject(project)
	data, err := json.MarshalIndent(project, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	defer clear(data)
	if len(data) > 64<<20 {
		return errors.New("Project JSON backup exceeds the 64 MiB limit")
	}

	directory := filepath.Dir(path)
	temporary, err := os.CreateTemp(directory, ".rizzbase-backup-*")
	if err != nil {
		return err
	}
	temporaryPath := temporary.Name()
	destination := temporaryPath + ".json"
	defer func() {
		for _, target := range []string{temporaryPath, destination} {
			if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
				result = errors.Join(result, fmt.Errorf("remove benchmark export file: %w", err))
			}
		}
	}()
	if err := temporary.Chmod(0600); err != nil {
		return errors.Join(err, temporary.Close())
	}
	written, err := temporary.Write(data)
	if err != nil {
		return errors.Join(err, temporary.Close())
	}
	if written != len(data) {
		return errors.Join(io.ErrShortWrite, temporary.Close())
	}
	if err := temporary.Sync(); err != nil {
		return errors.Join(err, temporary.Close())
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	if err := os.Link(temporaryPath, destination); err != nil {
		return err
	}
	return nil
}

func peakResidentBytes() (uint64, error) {
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0, fmt.Errorf("read peak RSS from /proc/self/status: %w", err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.HasPrefix(line, "VmHWM:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return 0, errors.New("invalid VmHWM entry")
		}
		kilobytes, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			return 0, fmt.Errorf("parse peak RSS: %w", err)
		}
		return kilobytes * 1024, nil
	}
	return 0, errors.New("VmHWM entry is missing")
}
