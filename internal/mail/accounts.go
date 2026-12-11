package mail

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// AccountInfo is one Mail account: its internal id (the host in mailbox
// URLs), its name, its own addresses and whether it is switched on.
type AccountInfo struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	Addresses []string `json:"addresses"`
	Enabled   bool     `json:"enabled"`
}

func buildAccountDetailsScript() string {
	return asPrelude() + strings.TrimSpace(`
set outText to ""
tell application "Mail"
	repeat with acc in every account
		set accID to ""
		try
			set accID to (id of acc as text)
		end try
		set accName to (name of acc as text)
		set accAddrs to ""
		try
			repeat with a in (get email addresses of acc)
				if accAddrs is not "" then set accAddrs to accAddrs & listSep
				set accAddrs to accAddrs & (a as text)
			end repeat
		end try
		set accOn to "true"
		try
			set accOn to ((enabled of acc) as text)
		end try
		if outText is not "" then set outText to outText & recordSep
		set outText to outText & accID & fieldSep & accName & fieldSep & accAddrs & fieldSep & accOn
	end repeat
end tell
return outText
`)
}

// AccountDetails asks Mail for every account with its addresses.
func (c *Client) AccountDetails(ctx context.Context) ([]AccountInfo, error) {
	raw, err := c.runScript(ctx, buildAccountDetailsScript())
	if err != nil {
		return nil, err
	}
	var out []AccountInfo
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	for _, row := range strings.Split(raw, RecordSep) {
		f := strings.Split(row, FieldSep)
		if len(f) != 4 || strings.TrimSpace(f[1]) == "" {
			continue
		}
		out = append(out, AccountInfo{
			ID:        strings.TrimSpace(f[0]),
			Name:      strings.TrimSpace(f[1]),
			Addresses: splitNonEmpty(f[2], ListSep),
			Enabled:   !strings.EqualFold(strings.TrimSpace(f[3]), "false"),
		})
	}
	return out, nil
}

// AccountCache keeps Mail's account list in a small file, so a search through
// the index needs neither Mail running nor a script call. It holds names and
// addresses only, never mail.
type AccountCache struct {
	path       string
	fetch      func(context.Context) ([]AccountInfo, error)
	maxAge     time.Duration
	minRefresh time.Duration
	now        func() time.Time

	mu  sync.Mutex
	mem *accountCacheFile
	// allow is the XCOM gate, asked before a kept list is handed out. nil
	// where XCOM does not enforce the switches.
	allow func(context.Context) error
}

// UseGate makes the cache ask allow before it hands out a kept list, so a
// switch that is off also hides the account list (G-5).
func (a *AccountCache) UseGate(allow func(context.Context) error) { a.allow = allow }

type accountCacheFile struct {
	Fetched  time.Time     `json:"fetched"`
	Accounts []AccountInfo `json:"accounts"`
}

// NewAccountCache keeps the list at path, fetched again after six hours, or
// sooner when the index shows an account the list does not know.
func NewAccountCache(path string, fetch func(context.Context) ([]AccountInfo, error)) *AccountCache {
	return &AccountCache{path: path, fetch: fetch, maxAge: 6 * time.Hour, minRefresh: 10 * time.Minute, now: time.Now}
}

// List returns the accounts, from memory, the file or Mail. When Mail cannot
// be asked, an old list is better than none.
func (a *AccountCache) List(ctx context.Context) ([]AccountInfo, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.allow != nil {
		if err := a.allow(ctx); err != nil {
			return nil, err
		}
	}
	if a.mem == nil {
		a.mem = a.read()
	}
	if a.mem != nil && a.now().Sub(a.mem.Fetched) < a.maxAge {
		return a.mem.Accounts, nil
	}
	return a.fetchLocked(ctx)
}

// Refresh asks Mail again, at most once every ten minutes, so an account
// that was removed but still has mail in the index does not cost a script
// call on every search.
func (a *AccountCache) Refresh(ctx context.Context) ([]AccountInfo, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.allow != nil {
		if err := a.allow(ctx); err != nil {
			return nil, err
		}
	}
	if a.mem == nil {
		a.mem = a.read()
	}
	if a.mem != nil && a.now().Sub(a.mem.Fetched) < a.minRefresh {
		return a.mem.Accounts, nil
	}
	return a.fetchLocked(ctx)
}

func (a *AccountCache) fetchLocked(ctx context.Context) ([]AccountInfo, error) {
	accounts, err := a.fetch(ctx)
	if err != nil {
		// A gate refusal is the answer, never a reason to hand out the
		// old list.
		if a.mem != nil && !IsGateError(err) {
			return a.mem.Accounts, nil
		}
		return nil, err
	}
	a.mem = &accountCacheFile{Fetched: a.now(), Accounts: accounts}
	a.write()
	return accounts, nil
}

func (a *AccountCache) read() *accountCacheFile {
	if a.path == "" {
		return nil
	}
	data, err := os.ReadFile(a.path)
	if err != nil {
		return nil
	}
	var f accountCacheFile
	if json.Unmarshal(data, &f) != nil || len(f.Accounts) == 0 {
		return nil
	}
	return &f
}

func (a *AccountCache) write() {
	if a.path == "" || a.mem == nil {
		return
	}
	data, err := json.Marshal(a.mem)
	if err != nil {
		return
	}
	if os.MkdirAll(filepath.Dir(a.path), 0o700) != nil {
		return
	}
	tmp := a.path + ".tmp"
	if os.WriteFile(tmp, data, 0o600) == nil {
		_ = os.Rename(tmp, a.path)
	}
}

// IDs maps account ids to names, the shape the index engine needs.
func (a *AccountCache) IDs(ctx context.Context) (map[string]string, error) {
	accounts, err := a.List(ctx)
	return idMap(accounts), err
}

// RefreshIDs is IDs after a refresh.
func (a *AccountCache) RefreshIDs(ctx context.Context) (map[string]string, error) {
	accounts, err := a.Refresh(ctx)
	return idMap(accounts), err
}

func idMap(accounts []AccountInfo) map[string]string {
	out := map[string]string{}
	for _, acc := range accounts {
		if acc.ID != "" {
			out[acc.ID] = acc.Name
		}
	}
	return out
}

// ErrUnknownScope means a --in value names no account and no folder form.
var ErrUnknownScope = errors.New("unknown scope")

// ResolveScope reads a scope the way Spark does: "" is every folder; an
// account name or one of its addresses is that account; "Account:Folder" or
// "address:Folder" is one folder; anything else is a folder name in every
// account. The folder must match exactly.
func ResolveScope(scope string, accounts []AccountInfo) (account, mailbox string) {
	scope = strings.TrimSpace(scope)
	if scope == "" {
		return "", ""
	}
	match := func(s string) string {
		f := foldText(strings.TrimSpace(s))
		if f == foldText(LocalAccount) {
			return LocalAccount
		}
		for _, acc := range accounts {
			if foldText(acc.Name) == f {
				return acc.Name
			}
			for _, addr := range acc.Addresses {
				if foldText(addr) == f {
					return acc.Name
				}
			}
		}
		return ""
	}
	if name := match(scope); name != "" {
		return name, ""
	}
	if i := strings.Index(scope, ":"); i > 0 {
		if name := match(scope[:i]); name != "" {
			return name, strings.TrimSpace(scope[i+1:])
		}
	}
	return "", scope
}
