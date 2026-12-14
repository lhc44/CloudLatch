package store

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

var (
	ErrNotFound = errors.New("not found")
	ErrConflict = errors.New("already exists")
)

type Device struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	Token          string `json:"token"`
	Paused         bool   `json:"paused"`
	ADBEnabled     bool   `json:"adb_enabled"`
	Model          string `json:"model,omitempty"`
	AndroidVersion string `json:"android_version,omitempty"`
	LastSeen       int64  `json:"last_seen"`
	CreatedAt      int64  `json:"created_at"`
}

type Visitor struct {
	ID          string `json:"id"`
	Fingerprint string `json:"fingerprint"`
	PublicKey   string `json:"public_key"`
	Hostname    string `json:"hostname"`
	Alias       string `json:"alias,omitempty"`
	RemoteIP    string `json:"remote_ip"`
	DeviceID    string `json:"device_id"`
	Status      string `json:"status"` // pending, approved, revoked
	Mode        string `json:"mode"`   // permanent, once
	CreatedAt   int64  `json:"created_at"`
	UpdatedAt   int64  `json:"updated_at"`
	LastUsedAt  int64  `json:"last_used_at"`
}

type Settings struct {
	ADBIdleTimeoutSec int    `json:"adb_idle_timeout_sec"` // default 60
	WebBgCutoffSec    int    `json:"web_bg_cutoff_sec"`    // default 15
	WebFgCapMin       int    `json:"web_fg_cap_min"`       // default 30 (0 = unlimited)
	PublicURL         string `json:"public_url"`           // e.g. https://phone.spacesi.dpdns.org
	LANServer         string `json:"lan_server,omitempty"` // e.g. http://192.168.31.157:8792
	MCPEnabled        bool   `json:"mcp_enabled,omitempty"`
	MCPAllowShell     bool   `json:"mcp_allow_shell,omitempty"`
	MCPToken          string `json:"mcp_token,omitempty"`
	AdminPassHash     string `json:"admin_pass_hash,omitempty"`
	CookieSecret      string `json:"cookie_secret,omitempty"`
}

type MCPKey struct {
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	Token          string   `json:"token"`
	AllowShell     bool     `json:"allow_shell,omitempty"`
	Disabled       bool     `json:"disabled,omitempty"`
	AllowedDevices []string `json:"allowed_devices,omitempty"` // empty = all devices
	CreatedAt      int64    `json:"created_at"`
	LastUsedAt     int64    `json:"last_used_at,omitempty"`
}

type persistedData struct {
	Devices  map[string]*Device  `json:"devices"`
	Visitors map[string]*Visitor `json:"visitors"`
	MCPKeys  map[string]*MCPKey  `json:"mcp_keys,omitempty"`
	Settings Settings            `json:"settings"`
}

type Store struct {
	mu   sync.RWMutex
	path string
	data persistedData
}

func RandomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	s := &Store{
		path: path,
		data: persistedData{
			Devices:  map[string]*Device{},
			Visitors: map[string]*Visitor{},
			MCPKeys:  map[string]*MCPKey{},
			Settings: Settings{
				ADBIdleTimeoutSec: 60,
				WebBgCutoffSec:    15,
				WebFgCapMin:       30,
			},
		},
	}
	raw, err := os.ReadFile(path)
	if err == nil && len(raw) > 0 {
		_ = json.Unmarshal(raw, &s.data)
		if s.data.Devices == nil {
			s.data.Devices = map[string]*Device{}
		}
		if s.data.Visitors == nil {
			s.data.Visitors = map[string]*Visitor{}
		}
		if s.data.MCPKeys == nil {
			s.data.MCPKeys = map[string]*MCPKey{}
		}
	}
	if s.data.Settings.ADBIdleTimeoutSec <= 0 {
		s.data.Settings.ADBIdleTimeoutSec = 60
	}
	if s.data.Settings.WebBgCutoffSec <= 0 {
		s.data.Settings.WebBgCutoffSec = 15
	}
	if s.data.Settings.CookieSecret == "" {
		s.data.Settings.CookieSecret = RandomHex(32)
		_ = s.saveLocked()
	}
	return s, nil
}

func (s *Store) saveLocked() error {
	raw, err := json.MarshalIndent(s.data, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

func (s *Store) Settings() Settings {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.data.Settings
}

func (s *Store) UpdateSettings(fn func(*Settings)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(&s.data.Settings)
	return s.saveLocked()
}

func (s *Store) ListDevices() []Device {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Device, 0, len(s.data.Devices))
	for _, d := range s.data.Devices {
		out = append(out, *d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt < out[j].CreatedAt })
	return out
}

func (s *Store) GetDevice(id string) (Device, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	d, ok := s.data.Devices[id]
	if !ok {
		return Device{}, false
	}
	return *d, true
}

func (s *Store) CreateDevice(id, name string) (Device, error) {
	id = strings.TrimSpace(id)
	name = strings.TrimSpace(name)
	if id == "" {
		id = "dev-" + RandomHex(4)
	}
	if name == "" {
		name = id
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.data.Devices[id]; exists {
		return Device{}, ErrConflict
	}
	now := time.Now().Unix()
	d := &Device{
		ID:         id,
		Name:       name,
		Token:      RandomHex(24),
		Paused:     false,
		ADBEnabled: true,
		CreatedAt:  now,
	}
	s.data.Devices[id] = d
	if err := s.saveLocked(); err != nil {
		return Device{}, err
	}
	return *d, nil
}

func (s *Store) UpdateDevice(id string, fn func(*Device)) (Device, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.data.Devices[id]
	if !ok {
		return Device{}, ErrNotFound
	}
	fn(d)
	if err := s.saveLocked(); err != nil {
		return Device{}, err
	}
	return *d, nil
}

func (s *Store) DeleteDevice(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.data.Devices[id]; !ok {
		return ErrNotFound
	}
	delete(s.data.Devices, id)
	return s.saveLocked()
}

func visitorKey(deviceID, fingerprint string) string {
	return deviceID + ":" + fingerprint
}

func (s *Store) ListVisitors() []Visitor {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Visitor, 0, len(s.data.Visitors))
	for _, v := range s.data.Visitors {
		out = append(out, *v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt > out[j].UpdatedAt })
	return out
}

func (s *Store) UpsertVisitorRequest(deviceID, fingerprint, pubKey, hostname, remoteIP string) (Visitor, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := visitorKey(deviceID, fingerprint)
	now := time.Now().Unix()
	if existing, ok := s.data.Visitors[k]; ok {
		existing.Hostname = hostname
		existing.RemoteIP = remoteIP
		existing.UpdatedAt = now
		if existing.Status == "approved" {
			existing.LastUsedAt = now
		}
		_ = s.saveLocked()
		return *existing, false, nil
	}
	v := &Visitor{
		ID:          RandomHex(8),
		Fingerprint: fingerprint,
		PublicKey:   pubKey,
		Hostname:    hostname,
		RemoteIP:    remoteIP,
		DeviceID:    deviceID,
		Status:      "pending",
		Mode:        "permanent",
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	s.data.Visitors[k] = v
	if err := s.saveLocked(); err != nil {
		return Visitor{}, false, err
	}
	return *v, true, nil
}

func (s *Store) SetVisitorStatus(id, status, mode string) (Visitor, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, v := range s.data.Visitors {
		if v.ID == id {
			v.Status = status
			if mode != "" {
				v.Mode = mode
			}
			v.UpdatedAt = time.Now().Unix()
			if err := s.saveLocked(); err != nil {
				return Visitor{}, err
			}
			return *v, nil
		}
	}
	return Visitor{}, ErrNotFound
}

func (s *Store) SetVisitorAlias(id, alias string) (Visitor, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	alias = strings.TrimSpace(alias)
	if len([]rune(alias)) > 48 {
		alias = string([]rune(alias)[:48])
	}
	for _, v := range s.data.Visitors {
		if v.ID == id {
			v.Alias = alias
			v.UpdatedAt = time.Now().Unix()
			if err := s.saveLocked(); err != nil {
				return Visitor{}, err
			}
			return *v, nil
		}
	}
	return Visitor{}, ErrNotFound
}

func (s *Store) DeleteVisitor(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, v := range s.data.Visitors {
		if v.ID == id {
			delete(s.data.Visitors, k)
			return s.saveLocked()
		}
	}
	return ErrNotFound
}

func (s *Store) ListMCPKeys() []MCPKey {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]MCPKey, 0, len(s.data.MCPKeys))
	for _, k := range s.data.MCPKeys {
		out = append(out, *k)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt > out[j].CreatedAt })
	return out
}

func CleanDeviceList(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, id := range in {
		id = strings.TrimSpace(id)
		if id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

func (s *Store) CreateMCPKey(name string, allowShell bool, allowedDevices []string) (MCPKey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	name = strings.TrimSpace(name)
	if name == "" {
		name = "MCP-" + RandomHex(2)
	}
	if len([]rune(name)) > 48 {
		name = string([]rune(name)[:48])
	}
	k := &MCPKey{
		ID:             RandomHex(6),
		Name:           name,
		Token:          RandomHex(16),
		AllowShell:     allowShell,
		AllowedDevices: CleanDeviceList(allowedDevices),
		CreatedAt:      time.Now().Unix(),
	}
	s.data.MCPKeys[k.ID] = k
	if err := s.saveLocked(); err != nil {
		return MCPKey{}, err
	}
	return *k, nil
}

func (s *Store) UpdateMCPKey(id string, fn func(*MCPKey)) (MCPKey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k, ok := s.data.MCPKeys[id]
	if !ok {
		return MCPKey{}, ErrNotFound
	}
	fn(k)
	if err := s.saveLocked(); err != nil {
		return MCPKey{}, err
	}
	return *k, nil
}

func (s *Store) DeleteMCPKey(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.data.MCPKeys[id]; !ok {
		return ErrNotFound
	}
	delete(s.data.MCPKeys, id)
	return s.saveLocked()
}

func (s *Store) TouchMCPKeyUsed(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if k, ok := s.data.MCPKeys[id]; ok {
		k.LastUsedAt = time.Now().Unix()
		_ = s.saveLocked()
	}
}
