// Command jobdump is a tiny test-only helper used by
// acceptance_recovery.sh to inspect the durable on-disk job document
// while postsvc is stopped (its HTTP API is down by definition then).
// Usage: jobdump <reanalysis-jobs.json> <jobId>
// Prints a single line: <status> <attempt> <finishedAt-or->"">
package main

import (
	"encoding/json"
	"fmt"
	"os"
)

type jobRecord struct {
	JobID      string `json:"jobId"`
	Status     string `json:"status"`
	Attempt    int    `json:"attempt"`
	FinishedAt string `json:"finishedAt"`
}

type document struct {
	Jobs []jobRecord `json:"jobs"`
}

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: jobdump <jobs.json> <jobId>")
		os.Exit(2)
	}
	raw, err := os.ReadFile(os.Args[1])
	if err != nil {
		fmt.Fprintf(os.Stderr, "read jobs file: %v\n", err)
		os.Exit(1)
	}
	var doc document
	if err := json.Unmarshal(raw, &doc); err != nil {
		fmt.Fprintf(os.Stderr, "parse jobs file: %v\n", err)
		os.Exit(1)
	}
	for _, j := range doc.Jobs {
		if j.JobID == os.Args[2] {
			fmt.Printf("%s %d %s\n", j.Status, j.Attempt, j.FinishedAt)
			return
		}
	}
	os.Exit(1) // unknown job id
}
