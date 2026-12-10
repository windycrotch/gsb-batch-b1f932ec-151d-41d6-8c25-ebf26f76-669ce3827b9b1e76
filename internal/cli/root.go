// Copyright 2026 The Casdoor Authors. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/casdoor/casdoor-cli/internal/auth"
	"github.com/casdoor/casdoor-cli/internal/config"
	"github.com/casdoor/casdoor-cli/internal/output"
	"github.com/casdoor/casdoor-go-sdk/casdoorsdk"
	"github.com/spf13/cobra"
)

// Version is set at build time with -ldflags "-X github.com/casdoor/casdoor-cli/internal/cli.Version=..."
var Version = "dev"

type app struct {
	profileName string
	output      string

	stdin  io.Reader
	stdout io.Writer
	stderr io.Writer

	cfg *config.Config
}

func init() {
	casdoorsdk.SetHttpClient(&http.Client{Timeout: 60 * time.Second})
}

// Execute runs the CLI and returns the exit code.
func Execute() int {
	root := newRootCommand(&app{stdin: os.Stdin, stdout: os.Stdout, stderr: os.Stderr})
	if err := root.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, "Error:", err)
		return 1
	}
	return 0
}

func newRootCommand(a *app) *cobra.Command {
	root := &cobra.Command{
		Use:           "casdoor",
		Short:         "Command line interface for Casdoor",
		Long:          "Manage Casdoor from the terminal: log in, then list, get, create, update and delete users, applications, roles, permissions and every other Casdoor object.",
		Version:       Version,
		SilenceUsage:  true,
		SilenceErrors: true,
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.Load()
			if err != nil {
				return err
			}
			a.cfg = cfg
			return nil
		},
	}
	root.SetIn(a.stdin)
	root.SetOut(a.stdout)
	root.SetErr(a.stderr)
	root.PersistentFlags().StringVar(&a.profileName, "profile", "", "the profile to use, $CASDOOR_PROFILE or the current profile by default")
	root.PersistentFlags().StringVarP(&a.output, "output", "o", "table", "output format: "+strings.Join(output.Formats, ", "))

	root.AddCommand(newLoginCommand(a), newLogoutCommand(a), newWhoamiCommand(a), newProfileCommand(a),
		newApiCommand(a), newEnforceCommand(a))
	for _, r := range resources {
		root.AddCommand(newResourceCommand(a, r))
	}
	return root
}

// profile returns the profile to use, with a fresh access token.
//
// Tokens that are still valid for more than a minute are returned directly: no
// refresh request and no config write, so 200 read-only commands do not rewrite
// the config.
//
// When a refresh is needed the whole reload-refresh-save sequence runs under a
// cross-process lock on the config file and re-reads the file inside the lock.
// Several processes using the same profile therefore refresh one at a time: the
// first one refreshes and persists the newest token, the others reload it and
// skip their own refresh. Every save is a full, atomically renamed document
// built from the latest file contents, so a concurrent process can never save
// an older token over a newer one or drop another profile. A failed refresh
// returns the readable cause without touching the file, so the previous login
// stays saved.
func (a *app) profile(ctx context.Context) (*config.Profile, error) {
	p := a.cfg.Resolve(a.profileName)
	if err := p.Validate(); err != nil {
		return nil, err
	}

	// Fast path: the saved/environment token is usable with more than the
	// refresh margin left.
	if !auth.NeedsRefresh(p) {
		return p, nil
	}
	if p.RefreshToken == "" {
		return nil, errors.New("the login has expired, run: casdoor login")
	}

	var result *config.Profile
	err := config.WithLock(a.cfg.File(), config.LockTimeout, func() error {
		// Never refresh from this process's startup snapshot: another process
		// may already have refreshed and saved a newer token (and possibly a
		// rotated refresh token).
		latest, err := config.LoadFile(a.cfg.File())
		if err != nil {
			return fmt.Errorf("reload the config before refreshing the login: %w", err)
		}
		fresh := latest.Resolve(a.profileName)

		if !auth.NeedsRefresh(fresh) {
			// A concurrent process won the refresh race and persisted a token
			// that is still good. Use it and do not write the config again.
			result = fresh
			a.cfg = latest
			return nil
		}
		if fresh.RefreshToken == "" {
			return errors.New("the login has expired, run: casdoor login")
		}

		refreshed, err := auth.Refresh(ctx, fresh)
		if err != nil {
			// Do not save anything: the on-disk config and the previous login
			// remain exactly as the last successful write left them.
			return err
		}
		if !refreshed {
			result = fresh
			a.cfg = latest
			return nil
		}

		savedName := latest.CurrentName(a.profileName)
		if saved, ok := latest.Profiles[savedName]; ok && os.Getenv("CASDOOR_ACCESS_TOKEN") == "" {
			// Copy only the rotated credentials onto the freshly loaded profile;
			// every other profile and setting in the document is preserved.
			saved.AccessToken = fresh.AccessToken
			saved.RefreshToken = fresh.RefreshToken
			saved.Expiry = fresh.Expiry
			if err = latest.Save(); err != nil {
				return fmt.Errorf("save the refreshed login of profile %q: %w", savedName, err)
			}
			a.cfg = latest
		}
		result = fresh
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// updateConfig serializes a config mutation across processes: it acquires the
// config lock, re-reads the current document from disk, applies mutate to that
// fresh Config and atomically saves it. The app's cached config is replaced with
// the saved one so later steps in the same command see the new state.
//
// Mutations that need a network call (such as login) should perform that call
// before invoking updateConfig; the lock is only held for the short
// read-modify-write commit.
func (a *app) updateConfig(mutate func(c *config.Config) error) error {
	return config.WithLock(a.cfg.File(), config.LockTimeout, func() error {
		c, err := config.LoadFile(a.cfg.File())
		if err != nil {
			return err
		}
		if err = mutate(c); err != nil {
			return err
		}
		if err = c.Save(); err != nil {
			return err
		}
		a.cfg = c
		return nil
	})
}

// client calls the API as the logged-in user, or as the application when there is no login.
func (a *app) client(ctx context.Context) (*casdoorsdk.Client, *config.Profile, error) {
	p, err := a.profile(ctx)
	if err != nil {
		return nil, nil, err
	}
	c := casdoorsdk.NewClient(p.Endpoint, p.ClientId, p.ClientSecret, "", p.Organization, p.Application)
	if p.AccessToken != "" {
		c = c.WithAccessToken(p.AccessToken)
	}
	return c, p, nil
}

func apiGet(c *casdoorsdk.Client, action string, query map[string]string) (*casdoorsdk.Response, error) {
	return c.DoGetResponse(c.GetUrl(action, query))
}

func apiPost(c *casdoorsdk.Client, action string, query map[string]string, body any) (*casdoorsdk.Response, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	return c.DoPost(action, query, data, false, false)
}

func (a *app) print(data any, columns []string) error {
	return output.Print(a.stdout, a.output, data, columns)
}
