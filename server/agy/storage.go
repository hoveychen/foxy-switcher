package agy

import (
	"errors"

	"github.com/hoveychen/foxy-switcher/server/openai"
	keyring "github.com/zalando/go-keyring"
)

// Storage is where agy reads its login. found=false means "not logged in".
type Storage interface {
	Load() (data []byte, found bool, err error)
	Save(data []byte) error
	Delete() error
	Kind() string
}

// Keyring is the minimal OS-keyring surface; swapped for a fake in tests.
type Keyring interface {
	Get(service, user string) (string, error)
	Set(service, user, password string) error
	Delete(service, user string) error
}

type systemKeyring struct{}

func (systemKeyring) Get(service, user string) (string, error) { return keyring.Get(service, user) }

// Set goes through openai.KeyringSet: same go-keyring base64 format agy
// itself writes (so agy decodes it), and on macOS the `security` child is
// always reaped. The item is created by /usr/bin/security — the same tool
// agy's go-keyring uses to read it — so agy never hits an ACL prompt.
func (systemKeyring) Set(service, user, password string) error {
	return openai.KeyringSet(service, user, password)
}
func (systemKeyring) Delete(service, user string) error { return keyring.Delete(service, user) }

// KeyringStorage is agy's default (and only observed) credential store:
// service "gemini", account "antigravity".
type KeyringStorage struct{ Keyring Keyring }

// DefaultStorage returns the system keyring storage.
func DefaultStorage() *KeyringStorage { return &KeyringStorage{Keyring: systemKeyring{}} }

func (s *KeyringStorage) Load() ([]byte, bool, error) {
	v, err := s.Keyring.Get(KeyringService, KeyringAccount)
	if errors.Is(err, keyring.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return []byte(v), true, nil
}

func (s *KeyringStorage) Save(data []byte) error {
	return s.Keyring.Set(KeyringService, KeyringAccount, string(data))
}

func (s *KeyringStorage) Delete() error {
	if err := s.Keyring.Delete(KeyringService, KeyringAccount); err != nil && !errors.Is(err, keyring.ErrNotFound) {
		return err
	}
	return nil
}

func (s *KeyringStorage) Kind() string { return "keyring" }

// ImportCurrent reads agy's current login and converts it to a store row.
func ImportCurrent(s Storage) (*Credential, error) {
	data, found, err := s.Load()
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, errors.New("agy is not logged in (no keyring entry gemini/antigravity)")
	}
	return ParseCredential(data)
}
