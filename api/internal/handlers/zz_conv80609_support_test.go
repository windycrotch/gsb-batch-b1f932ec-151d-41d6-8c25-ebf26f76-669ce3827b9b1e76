package handlers

import (
	"fmt"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/torrin-app/torrin/api/internal/middleware"
	"github.com/torrin-app/torrin/shared/jobs"
)

type conv80609Pub struct {
	mu        sync.Mutex
	published []string
}

func (p *conv80609Pub) Publish(subject string, _ any) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.published = append(p.published, subject)
	return nil
}

func (p *conv80609Pub) count(subject string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, s := range p.published {
		if s == subject {
			n++
		}
	}
	return n
}

func conv80609NZB(segment string) []byte {
	return []byte(fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<nzb xmlns="http://www.newzbin.com/DTD/2003/nzb">
  <head><meta type="title">Conv80609 Release</meta></head>
  <file poster="t" date="1" subject="[1/1] - &quot;conv80609.mkv&quot; yEnc (1/1)">
    <groups><group>alt.binaries.test</group></groups>
    <segments><segment bytes="1000" number="1">%s</segment></segments>
  </file>
</nzb>`, segment))
}

func conv80609Server(t *testing.T, repo *conv80609Repo, pub *conv80609Pub, budget int64) *Server {
	t.Helper()
	slots := middleware.NewSlotTracker(repo)
	slots.Configure(budget, 100)
	return New(Deps{Jobs: repo, Store: &fakeStore{}, Bus: pub, Slots: slots, Budget: budget})
}

func conv80609Percentile(ds []time.Duration, q float64) time.Duration {
	sorted := append([]time.Duration(nil), ds...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	idx := int(float64(len(sorted)-1) * q)
	return sorted[idx]
}
