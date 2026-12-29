package server

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/gofrs/flock"

	"amai-agent/internal/app/home"
	"amai-agent/internal/execution/state/store"
)

// Client is a program on another device that was paired with this agent. Its
// token is only known to itself; what is kept here is a hash.
type Client struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	TokenHash string    `json:"token_sha256,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// Clients are the paired clients of a data root. The file is read every time,
// so that a removed client is locked out at once, whoever removed it.
type Clients struct{ Home home.Home }

func (c Clients) path() string { return filepath.Join(c.Home.CredentialsDir(), "clients.json") }

func (c Clients) List() ([]Client, error) {
	data, err := os.ReadFile(c.path())
	if errors.Is(err, fs.ErrNotExist) {
		return []Client{}, nil
	}
	if err != nil {
		return nil, err
	}
	list := []Client{}
	return list, json.Unmarshal(data, &list)
}

func (c Clients) edit(change func([]Client) ([]Client, error)) error {
	lock := flock.New(filepath.Join(c.Home.RunDir(), "clients.lock"))
	if err := lock.Lock(); err != nil {
		return err
	}
	defer lock.Unlock()
	list, err := c.List()
	if err != nil {
		return err
	}
	if list, err = change(list); err != nil {
		return err
	}
	data, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	return home.WriteFile(c.path(), append(data, '\n'), 0o600)
}

func (c Clients) add(name string, tokenHash []byte) (Client, error) {
	v := Client{ID: home.NewID(), Name: name, TokenHash: hex.EncodeToString(tokenHash), CreatedAt: time.Now().Truncate(time.Second)}
	return v, c.edit(func(list []Client) ([]Client, error) {
		// The same client pairs again with the same token: replace it.
		list = slices.DeleteFunc(list, func(o Client) bool { return o.TokenHash == v.TokenHash })
		return append(list, v), nil
	})
}

// Remove ends a client's access.
func (c Clients) Remove(id string) error {
	return c.edit(func(list []Client) ([]Client, error) {
		n := len(list)
		if list = slices.DeleteFunc(list, func(o Client) bool { return o.ID == id }); len(list) == n {
			return nil, store.ErrNotFound
		}
		return list, nil
	})
}

// allowed reports whether a token belongs to a paired client.
func (c Clients) allowed(token string) bool {
	list, err := c.List()
	if err != nil {
		return false
	}
	sum := sha256.Sum256([]byte(token))
	got := []byte(hex.EncodeToString(sum[:]))
	return slices.ContainsFunc(list, func(o Client) bool { return subtle.ConstantTimeCompare(got, []byte(o.TokenHash)) == 1 })
}
