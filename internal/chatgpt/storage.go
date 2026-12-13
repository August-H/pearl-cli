// Package chatgpt implements OpenAI's public-client ChatGPT plan sign-in flow.
// Credentials belong to Pearl and are never imported from other applications.
package chatgpt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/August-H/pearl-cli/internal/filelock"
	"github.com/August-H/pearl-cli/internal/pearlpaths"
)

const (
	UsageURL            = "https://chatgpt.com/#settings/Usage"
	maxCredentialsBytes = 1 << 20
)

type Account struct {
	ClientID     string    `json:"client_id"`
	Issuer       string    `json:"issuer"`
	Subject      string    `json:"subject"`
	Email        string    `json:"email"`
	AccessToken  string    `json:"access_token,omitempty"`
	RefreshToken string    `json:"refresh_token,omitempty"`
	IDToken      string    `json:"-"`
	Scopes       string    `json:"scopes,omitempty"`
	ExpiresAt    time.Time `json:"expires_at"`
}

type credentials struct {
	HostID   string    `json:"ext_agent_host_id"`
	Active   string    `json:"active_client_id,omitempty"`
	Accounts []Account `json:"accounts,omitempty"`
}

func (s *credentials) active() *Account {
	for i := range s.Accounts {
		if s.Accounts[i].ClientID == s.Active {
			return &s.Accounts[i]
		}
	}
	return nil
}

var credentialsGate = make(chan struct{}, 1)

// withCredentials serializes rotation across goroutines in this process as well
// as across the CLI and daemon processes.
func (c *Client) withCredentials(ctx context.Context, fn func(string, *credentials) error) error {
	select {
	case credentialsGate <- struct{}{}:
		defer func() { <-credentialsGate }()
	case <-ctx.Done():
		return ctx.Err()
	}
	paths, err := pearlpaths.Resolve()
	if err != nil {
		return err
	}
	if err := pearlpaths.Ensure(paths); err != nil {
		return err
	}
	lockPath := filepath.Join(paths.Directory, "chatgpt.lock")
	lock, err := openNoFollow(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	lockInfo, err := lock.Stat()
	if err != nil {
		return err
	}
	if !lockInfo.Mode().IsRegular() {
		return errors.New("ChatGPT lock file must be a regular file")
	}
	if err := lock.Chmod(0o600); err != nil {
		return err
	}
	if err := pearlpaths.RestrictPath(lockPath); err != nil {
		return err
	}
	for {
		locked, err := filelock.TryLock(lock)
		if err != nil {
			return err
		}
		if locked {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
	defer filelock.Unlock(lock)
	var saved credentials
	if err := loadCredentials(filepath.Join(paths.Directory, "chatgpt.json"), &saved); err != nil {
		return err
	}
	return fn(paths.Directory, &saved)
}

func loadCredentials(path string, saved *credentials) error {
	file, err := openNoFollow(path, os.O_RDONLY, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("ChatGPT credentials file must be a regular file")
	}
	if err := verifyCredentialFileMode(info); err != nil {
		return err
	}
	data, err := io.ReadAll(io.LimitReader(file, maxCredentialsBytes+1))
	if err != nil {
		return err
	}
	if len(data) > maxCredentialsBytes {
		return errors.New("ChatGPT credentials file exceeds maximum size")
	}
	if err := json.Unmarshal(data, saved); err != nil {
		return fmt.Errorf("read ChatGPT credentials: %w", err)
	}
	return nil
}

func saveCredentials(dir string, saved *credentials) error {
	if dir == "" {
		return errors.New("ChatGPT credentials directory is not set")
	}
	for i := range saved.Accounts {
		saved.Accounts[i].IDToken = ""
	}
	data, err := json.MarshalIndent(saved, "", "  ")
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, ".chatgpt-*")
	if err != nil {
		return err
	}
	tmpName := file.Name()
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(tmpName)
		}
	}()
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		return err
	}
	if _, err := file.Write(append(data, '\n')); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := pearlpaths.RestrictPath(tmpName); err != nil {
		return err
	}
	target := filepath.Join(dir, "chatgpt.json")
	if err := replaceFile(tmpName, target); err != nil {
		return err
	}
	renamed = true
	return pearlpaths.RestrictPath(target)
}

// AccountInfo deliberately excludes all credentials.
type AccountInfo struct {
	ClientID  string
	Email     string
	Active    bool
	Connected bool
	PlanUsage bool
}

func (c *Client) Accounts(ctx context.Context) ([]AccountInfo, error) {
	var accounts []AccountInfo
	err := c.withCredentials(ctx, func(_ string, s *credentials) error {
		for _, a := range s.Accounts {
			accounts = append(accounts, AccountInfo{a.ClientID, a.Email, a.ClientID == s.Active, a.AccessToken != "", hasScope(a.Scopes, "chatgpt.tokens.use.direct")})
		}
		return nil
	})
	return accounts, err
}

func (c *Client) Select(ctx context.Context, id string) error {
	return c.withCredentials(ctx, func(dir string, s *credentials) error {
		for _, a := range s.Accounts {
			if a.ClientID == id && a.AccessToken != "" {
				s.Active = id
				return saveCredentials(dir, s)
			}
		}
		return errors.New("connected ChatGPT account not found; run `pearl auth accounts`")
	})
}
