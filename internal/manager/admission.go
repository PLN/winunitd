package manager

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/PLN/winunitd/internal/protocol"
)

const maxAdmissionErrorBytes = 1024

// UserAdmission is copied on installation; callers cannot mutate live policy.
type UserAdmission struct {
	Mode  string            `json:"mode"`
	Users map[string]string `json:"users"`
}

// SetUserAdmission publishes an immutable policy before attempting revocation.
// Failed stops remain owned and can be retried by applying the same policy.
func (h *UserHost) SetUserAdmission(p UserAdmission) error {
	p, err := p.validated()
	if err != nil {
		return err
	}
	revoked, err := h.acceptAdmissionPolicy(p)
	if err != nil {
		return err
	}
	// Side by side: each manager gets the whole limit within this one wait. It
	// ends when the host closes: the shutdown waits for every stop itself.
	ctx, cancel := h.stopContext(h.life)
	defer cancel()
	results := make([]error, len(revoked))
	var stops sync.WaitGroup
	for i, key := range revoked {
		stops.Go(func() { results[i] = h.revokeUser(ctx, key) })
	}
	stops.Wait()
	return errors.Join(results...)
}

func (h *UserHost) revokeUser(ctx context.Context, key userKey) error {
	unlock, err := h.ops.lockContext(ctx, key.String())
	if err != nil {
		return fmt.Errorf("user manager %s: its start or stop in progress did not finish: %w", key, err)
	}
	defer unlock()
	inst, revoke := h.acceptAdmissionRevocation(key)
	if !revoke {
		return nil
	}
	return h.killUserInstance(ctx, inst)
}

// WatchUserAdmission reconciles file-based opt-in and administrator edits.
// Each class reserves one owned worker before spawning. A blocked policy read
// and a blocked session pass cannot prevent scheduling the other class.
func (h *UserHost) WatchUserAdmission(ctx context.Context, path string) {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if ctx.Err() != nil {
			return
		}
		h.scheduleAdmissionRefresh(path)
		h.scheduleReconcile()
	}
}

func (h *UserHost) scheduleAdmissionRefresh(path string) {
	work, err := h.acceptUserWorkClass(userWorkPolicy)
	if err != nil {
		return
	}
	go func() {
		defer h.finishNativeUserWork(work, nil)
		h.refreshUserLevels() // first: a revocation below waits for its managers
		p, err := LoadUserAdmission(path)
		if err != nil {
			h.cfg.Logf("user admission policy: %v", err)
		}
		h.mu.Lock()
		h.admissionError = cutText(waitFailMessage(err), maxAdmissionErrorBytes)
		if err != nil {
			p = h.admission
		}
		h.mu.Unlock()
		if err := h.SetUserAdmission(p); err != nil {
			h.cfg.Logf("user admission reconciliation: %v", err)
		}
	}()
}

func (p UserAdmission) validated() (UserAdmission, error) {
	if p.Mode == "" {
		p.Mode = "explicit"
	}
	if p.Mode != "explicit" && p.Mode != "unit-files" {
		return UserAdmission{}, fmt.Errorf("unknown user admission mode")
	}
	out := UserAdmission{Mode: p.Mode, Users: make(map[string]string, len(p.Users))}
	for sid, rule := range p.Users {
		if !protocol.ValidSID(sid) {
			return UserAdmission{}, fmt.Errorf("invalid user admission SID")
		}
		if rule != "enabled" && rule != "disabled" && rule != "inherit" {
			return UserAdmission{}, fmt.Errorf("invalid user admission override")
		}
		out.Users[sid] = rule
	}
	return out, nil
}

// decision returns whether admission is granted or requires a user-file probe.
func (p UserAdmission) decision(sid string) (allow, probe bool) {
	if !protocol.ValidSID(sid) {
		return false, false
	}
	switch p.Users[sid] {
	case "enabled":
		return true, false
	case "disabled":
		return false, false
	}
	return false, p.Mode == "unit-files"
}

// LoadUserAdmission reads a bounded, administrator-owned machine policy.
// Missing policy means explicit admission with an empty allowlist.
func LoadUserAdmission(path string) (UserAdmission, error) {
	data, err := readPolicyFile(path)
	if os.IsNotExist(err) {
		return (UserAdmission{}).validated()
	}
	if err != nil {
		return UserAdmission{}, err
	}
	return parseUserAdmission(data)
}

func parseUserAdmission(data []byte) (UserAdmission, error) {
	var p UserAdmission
	if err := decodePolicy(data, &p, "mode", "users"); err != nil {
		return UserAdmission{}, fmt.Errorf("invalid user admission policy: %w", err)
	}
	return p.validated()
}

// readPolicyFile reads a machine policy of at most 64 KiB that only SYSTEM and
// administrators can write.
func readPolicyFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if err := policyFileTrusted(f); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(f, (64<<10)+1))
	if err != nil {
		return nil, err
	}
	if len(data) > 64<<10 {
		return nil, fmt.Errorf("policy file exceeds 64 KiB")
	}
	return data, nil
}

// decodePolicy decodes exactly one JSON value into p. It refuses duplicate
// keys, and at the top level any key that is not one of fields to the letter.
func decodePolicy(data []byte, p any, fields ...string) error {
	if err := uniquePolicyKeys(json.NewDecoder(bytes.NewReader(data)), 0, fields); err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(p); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return fmt.Errorf("trailing content")
	}
	return nil
}

func uniquePolicyKeys(d *json.Decoder, depth int, fields []string) error {
	if depth > 4 {
		return fmt.Errorf("nesting exceeds limit")
	}
	t, err := d.Token()
	if err != nil {
		return err
	}
	delim, ok := t.(json.Delim)
	if !ok {
		return nil
	}
	if delim != '{' && delim != '[' {
		return fmt.Errorf("invalid JSON")
	}
	seen := map[string]bool{}
	for d.More() {
		if delim == '{' {
			key, err := d.Token()
			if err != nil {
				return err
			}
			name, ok := key.(string)
			if !ok || seen[name] {
				return fmt.Errorf("duplicate or invalid key")
			}
			if depth == 0 && !slices.Contains(fields, name) {
				return fmt.Errorf("unknown field")
			}
			seen[name] = true
		}
		if err := uniquePolicyKeys(d, depth+1, fields); err != nil {
			return err
		}
	}
	_, err = d.Token()
	return err
}
