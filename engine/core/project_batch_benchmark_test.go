package core

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
)

// abtxSetupBatchBenchmarkProject creates a project with one lobby holding 100
// yaps so a 100-mutation batch updates fixed documents without growing the
// snapshot across benchmark iterations.
func abtxSetupBatchBenchmarkProject(b *testing.B, indexed bool) (string, string, string) {
	b.Helper()
	path := filepath.Join(b.TempDir(), "batch-bench.rizz")
	const passphrase = "batch-benchmark-passphrase"
	if _, err := CreateProject(path, "batch benchmark", passphrase); err != nil {
		b.Fatal(err)
	}
	lobby, err := CreateLobby(path, passphrase, "bench lobby")
	if err != nil {
		b.Fatal(err)
	}
	yaps := make([]YapInput, MaxProjectBatchMutations)
	for i := 0; i < MaxProjectBatchMutations; i++ {
		yaps[i] = YapInput{
			ID:   fmt.Sprintf("yap-%03d", i),
			Data: json.RawMessage(fmt.Sprintf(`{"i":%d,"payload":"%064d"}`, i, i)),
		}
	}
	if _, err := CreateYaps(path, passphrase, lobby.ID, yaps); err != nil {
		b.Fatal(err)
	}
	if indexed {
		if err := CreateProjectIndex(path, passphrase, "item", "i"); err != nil {
			b.Fatal(err)
		}
	}
	return path, passphrase, lobby.ID
}

// BenchmarkApplyProjectBatch100Updates measures a 100-mutation update batch
// against a fixed-size project (the A5 budget shape).
func BenchmarkApplyProjectBatch100Updates(b *testing.B) {
	path, passphrase, lobbyID := abtxSetupBatchBenchmarkProject(b, false)
	mutations := make([]BatchMutation, MaxProjectBatchMutations)
	b.ResetTimer()
	for iteration := 0; iteration < b.N; iteration++ {
		for i := 0; i < MaxProjectBatchMutations; i++ {
			mutations[i] = BatchMutation{
				Operation: "yap.update", LobbyID: lobbyID, YapID: fmt.Sprintf("yap-%03d", i),
				Data: json.RawMessage(fmt.Sprintf(`{"i":%d,"r":%d}`, i, iteration)),
			}
		}
		if err := ApplyProjectBatch(path, passphrase, mutations); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkApplyProjectBatch100UpdatesWithIndex adds the encrypted index
// rebuild and sidecar publish to each 100-mutation commit.
func BenchmarkApplyProjectBatch100UpdatesWithIndex(b *testing.B) {
	path, passphrase, lobbyID := abtxSetupBatchBenchmarkProject(b, true)
	mutations := make([]BatchMutation, MaxProjectBatchMutations)
	b.ResetTimer()
	for iteration := 0; iteration < b.N; iteration++ {
		for i := 0; i < MaxProjectBatchMutations; i++ {
			mutations[i] = BatchMutation{
				Operation: "yap.update", LobbyID: lobbyID, YapID: fmt.Sprintf("yap-%03d", i),
				Data: json.RawMessage(fmt.Sprintf(`{"i":%d,"r":%d}`, i, iteration)),
			}
		}
		if err := ApplyProjectBatch(path, passphrase, mutations); err != nil {
			b.Fatal(err)
		}
	}
}
