// Copyright 2026 Staffbase GmbH.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
// SPDX-License-Identifier: Apache-2.0

package grafana

import "sync"

// TokenRefresher is the token state shared by clients using the same
// token_command.
//
// Instances of a registry commonly share a single token_command, and their
// tokens expire together. Giving every client its own refresh would run the
// command once per instance — a refresh storm that dominates a batch query.
// One TokenRefresher per command means the first client to see a 401 runs the
// command and every other client, in this batch and in later requests, reuses
// the token it printed.
//
// Until a refresh succeeds each client keeps the token it was constructed with,
// so an instance whose own token still works is not disturbed by a sibling's
// refresh. Once a refresh succeeds, the new token serves every client of the
// group, as the command minted one token for all of them.
//
// A failed run is shared by everyone waiting on it, but not remembered: the
// group stays unrefreshed, so the next 401 tries again. A helper that was
// briefly unavailable does not disable the server until a restart.
type TokenRefresher struct {
	// command is the token_command verbatim, with any {url} left for the
	// triggering client to substitute.
	command string
	mu      sync.Mutex
	token   string
	// refreshed reports whether a command run has succeeded, and token is the
	// one it printed. Before that, clients use their own token.
	refreshed bool
	// flight is the refresh in progress, if any; waiters share its result.
	flight *tokenFlight
}

// tokenFlight is one execution of token_command, observed by every client
// that joined while it was running.
type tokenFlight struct {
	done  chan struct{}
	token string
	err   error
}

// NewTokenRefresher returns a refresher for command. command must not be empty.
func NewTokenRefresher(command string) *TokenRefresher {
	return &TokenRefresher{command: command}
}

// Token returns the refreshed token and whether one is in effect. Until a
// command run succeeds there is none, and clients use their own token.
func (r *TokenRefresher) Token() (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.token, r.refreshed
}

// Refresh returns a fresh token, running the command unless another client
// has already refreshed the group.
//
// stale is the token the client's server just rejected. If the group already
// holds a different token, that one is returned without running the command
// again. If a refresh is still running, the caller waits for it instead of
// starting a second one, so a burst of 401s costs one execution. baseURL is
// what {url} is replaced with, i.e. the URL of the client that triggered it.
func (r *TokenRefresher) Refresh(stale, baseURL string) (string, error) {
	r.mu.Lock()
	if r.refreshed && r.token != stale {
		token := r.token
		r.mu.Unlock()
		return token, nil
	}
	if f := r.flight; f != nil {
		r.mu.Unlock()
		<-f.done
		return f.token, f.err
	}
	f := &tokenFlight{done: make(chan struct{})}
	r.flight = f
	r.mu.Unlock()

	// Run outside the lock: other clients must be able to join the flight and
	// wait for it, not block the command itself.
	token, err := runTokenCommand(r.command, baseURL)

	r.mu.Lock()
	f.token, f.err = token, err
	if err == nil {
		r.token, r.refreshed = token, true
	}
	r.flight = nil
	r.mu.Unlock()
	close(f.done)
	return token, err
}
