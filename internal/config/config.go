package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
)

// ChannelRef describes a Telegram channel or chat.
type ChannelRef struct {
	ID       int64  `json:"id"`
	Title    string `json:"title"`
	Username string `json:"username,omitempty"`
}

// DisplayName formats a channel title with optional @username.
func (c ChannelRef) DisplayName() string {
	if c.Username != "" {
		if c.Title != "" {
			return c.Title + " (@" + c.Username + ")"
		}
		return "@" + c.Username
	}
	if c.Title != "" {
		return c.Title
	}
	return "Канал"
}

// TargetChannel represents a destination duplicate channel.
type TargetChannel struct {
	ID          int64  `json:"id"`
	Title       string `json:"title"`
	Username    string `json:"username,omitempty"`
	Enabled     bool   `json:"enabled"`
	Footer      string `json:"footer,omitempty"`
	StripSource bool   `json:"strip_source"`
	LastError   string `json:"last_error,omitempty"`
}

// Ref returns the ChannelRef view of the target channel.
func (t TargetChannel) Ref() ChannelRef {
	return ChannelRef{ID: t.ID, Title: t.Title, Username: t.Username}
}

// SourceChannel represents a mother/source channel and its dedicated list of destination duplicate channels.
type SourceChannel struct {
	ID       int64           `json:"id"`
	Title    string          `json:"title"`
	Username string          `json:"username,omitempty"`
	Enabled  bool            `json:"enabled"`
	Targets  []TargetChannel `json:"targets"`
}

// Ref returns the ChannelRef view of the source channel.
func (s SourceChannel) Ref() ChannelRef {
	return ChannelRef{ID: s.ID, Title: s.Title, Username: s.Username}
}

// DisplayName returns a human-readable channel label for the source channel.
func (s SourceChannel) DisplayName() string {
	return s.Ref().DisplayName()
}

// ActiveTargets returns all enabled target channels attached to this source channel.
func (s SourceChannel) ActiveTargets() []TargetChannel {
	out := make([]TargetChannel, 0, len(s.Targets))
	for _, t := range s.Targets {
		if t.Enabled {
			out = append(out, t)
		}
	}
	return out
}

// FindTarget looks up a target channel by chat ID inside this source channel.
func (s SourceChannel) FindTarget(targetID int64) (TargetChannel, bool) {
	for _, t := range s.Targets {
		if t.ID == targetID {
			return t, true
		}
	}
	return TargetChannel{}, false
}

// FilterStrictness controls sensitivity of the deterministic non-AI ad filter.
type FilterStrictness string

const (
	FilterStrictnessLight    FilterStrictness = "light"
	FilterStrictnessBalanced FilterStrictness = "balanced"
	FilterStrictnessStrict   FilterStrictness = "strict"
)

// FilterConfig controls the hybrid ad filtering (deterministic rules + optional free Gemini AI) and optional AI rewrite pipeline.
type FilterConfig struct {
	Enabled         bool             `json:"enabled"`
	BlockURLButtons bool             `json:"block_url_buttons"`
	Strictness      FilterStrictness `json:"strictness"`
	StopKeywords    []string         `json:"stop_keywords"`
	AIEnabled       bool             `json:"ai_enabled"`
	GeminiAPIKey    string           `json:"gemini_api_key,omitempty"`
	GeminiModel     string           `json:"gemini_model,omitempty"` // "" or "auto" = free Gemini cascade
	RewriteEnabled  bool             `json:"rewrite_enabled"`
	ExtraPrompt     string           `json:"extra_prompt,omitempty"`
}

// UserbotMode controls when the MTProto userbot reader mirrors source channels.
type UserbotMode string

const (
	UserbotModeAuto   UserbotMode = "auto"   // Read via userbot whenever the bot is not admin in a source channel
	UserbotModeAlways UserbotMode = "always" // Always read source channels via userbot
	UserbotModeOff    UserbotMode = "off"    // Disable userbot reader
)

// UserbotConfig stores settings for the optional MTProto reader account bound via the bot UI.
type UserbotConfig struct {
	Mode             UserbotMode   `json:"mode"`
	Phone            string        `json:"phone,omitempty"`
	AppID            int           `json:"app_id,omitempty"`
	AppHash          string        `json:"app_hash,omitempty"`
	UserID           int64         `json:"user_id,omitempty"`
	Username         string        `json:"username,omitempty"`
	AutoCleanDMHours int           `json:"auto_clean_dm_hours"`
	LastMsgIDs       map[int64]int `json:"last_msg_ids,omitempty"`
}

// IsConfigured reports whether API credentials and phone number are set for MTProto auth.
func (u UserbotConfig) IsConfigured() bool {
	return u.AppID > 0 && u.AppHash != "" && u.Phone != ""
}

// Config is the persistent bot configuration stored as JSON.
type Config struct {
	AdminIDs               []int64          `json:"admin_ids"`
	AdminNames             map[int64]string `json:"admin_names,omitempty"`
	Enabled                bool             `json:"enabled"`
	SourceChannel          *ChannelRef     `json:"source_channel,omitempty"`  // Legacy single source
	TargetChannels         []TargetChannel `json:"target_channels,omitempty"` // Legacy global targets
	SourceChannels         []SourceChannel `json:"source_channels"`
	KnownChats             []ChannelRef    `json:"known_chats,omitempty"`
	LogChatID              int64           `json:"log_chat_id,omitempty"`
	LogChatTitle           string          `json:"log_chat_title,omitempty"`
	LogDisabled            bool            `json:"log_disabled"`
	SyncEdits              bool            `json:"sync_edits"`
	DelayBetweenTargetsSec int             `json:"delay_between_targets_sec"`
	MinTargetIntervalSec   int             `json:"min_target_interval_sec"`
	DedupeHours            int             `json:"dedupe_hours"`
	Filter                 FilterConfig    `json:"filter"`
	Userbot                UserbotConfig   `json:"userbot"`
}

// FindSource finds a configured source channel by chat ID.
func (c Config) FindSource(id int64) (SourceChannel, bool) {
	for _, s := range c.SourceChannels {
		if s.ID == id {
			return s, true
		}
	}
	return SourceChannel{}, false
}

// HasTargetAnywhere checks whether targetID is already attached to any source channel.
func (c Config) HasTargetAnywhere(targetID int64) bool {
	for _, s := range c.SourceChannels {
		if _, ok := s.FindTarget(targetID); ok {
			return true
		}
	}
	for _, t := range c.TargetChannels {
		if t.ID == targetID {
			return true
		}
	}
	return false
}

// ActiveSources returns all enabled source channels.
func (c Config) ActiveSources() []SourceChannel {
	out := make([]SourceChannel, 0, len(c.SourceChannels))
	for _, s := range c.SourceChannels {
		if s.Enabled {
			out = append(out, s)
		}
	}
	return out
}

// DefaultConfig returns sensible initial settings for standalone channel mirroring.
func DefaultConfig() Config {
	return Config{
		Enabled:                true,
		LogDisabled:            true, // Quiet mode by default so blocked posts don't flood admin DM
		SyncEdits:              true,
		DelayBetweenTargetsSec: 3,
		MinTargetIntervalSec:   30,
		DedupeHours:            24,
		Filter: FilterConfig{
			Enabled:         true,
			BlockURLButtons: true,
			Strictness:      FilterStrictnessBalanced,
			StopKeywords: []string{
				"#reklama",
				"#реклама",
				"#rek",
				"#hamkorlik",
				"#promo",
				"#ad",
				"reklama huquqi asosida",
				"на правах рекламы",
				"erid:",
			},
		},
		Userbot: UserbotConfig{
			Mode:             UserbotModeAuto,
			AutoCleanDMHours: 12,
		},
	}
}

// Store provides thread-safe atomic persistence of Config.
type Store struct {
	mu   sync.RWMutex
	path string
	cfg  Config
}

// LoadOrCreate loads config from path or initializes a default config file.
func LoadOrCreate(path string, seedAdminID int64) (*Store, error) {
	cfg := DefaultConfig()
	raw, err := os.ReadFile(path)
	if err == nil {
		if uerr := json.Unmarshal(raw, &cfg); uerr != nil {
			return nil, uerr
		}
		if cfg.Userbot.Mode == "" {
			cfg.Userbot.Mode = UserbotModeAuto
		}
		if cfg.Filter.Strictness == "" {
			cfg.Filter.Strictness = FilterStrictnessBalanced
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	migrated := false
	if cfg.SourceChannel != nil {
		if _, exists := cfg.FindSource(cfg.SourceChannel.ID); !exists {
			cfg.SourceChannels = append(cfg.SourceChannels, SourceChannel{
				ID:       cfg.SourceChannel.ID,
				Title:    cfg.SourceChannel.Title,
				Username: cfg.SourceChannel.Username,
				Enabled:  true,
			})
		}
		cfg.SourceChannel = nil
		migrated = true
	}
	if len(cfg.SourceChannels) > 0 && len(cfg.TargetChannels) > 0 {
		src := &cfg.SourceChannels[0]
		for _, lt := range cfg.TargetChannels {
			if lt.ID == src.ID {
				continue
			}
			if _, exists := src.FindTarget(lt.ID); !exists {
				src.Targets = append(src.Targets, lt)
			}
		}
		cfg.TargetChannels = nil
		migrated = true
	}

	if seedAdminID != 0 && !containsInt64(cfg.AdminIDs, seedAdminID) {
		cfg.AdminIDs = append(cfg.AdminIDs, seedAdminID)
	}

	s := &Store{path: path, cfg: cfg}
	if errors.Is(err, os.ErrNotExist) || seedAdminID != 0 || migrated {
		if serr := s.saveLocked(); serr != nil {
			return nil, serr
		}
	}
	return s, nil
}

// Snapshot returns a deep-enough copy of the current configuration.
func (s *Store) Snapshot() Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	cp := s.cfg
	cp.AdminIDs = append([]int64(nil), s.cfg.AdminIDs...)
	if len(s.cfg.AdminNames) > 0 {
		cp.AdminNames = make(map[int64]string, len(s.cfg.AdminNames))
		for k, v := range s.cfg.AdminNames {
			cp.AdminNames[k] = v
		}
	}
	cp.SourceChannels = make([]SourceChannel, len(s.cfg.SourceChannels))
	for i, src := range s.cfg.SourceChannels {
		cp.SourceChannels[i] = src
		cp.SourceChannels[i].Targets = append([]TargetChannel(nil), src.Targets...)
	}
	cp.TargetChannels = append([]TargetChannel(nil), s.cfg.TargetChannels...)
	cp.KnownChats = append([]ChannelRef(nil), s.cfg.KnownChats...)
	cp.Filter.StopKeywords = append([]string(nil), s.cfg.Filter.StopKeywords...)
	cp.SourceChannel = nil
	if len(s.cfg.Userbot.LastMsgIDs) > 0 {
		cp.Userbot.LastMsgIDs = make(map[int64]int, len(s.cfg.Userbot.LastMsgIDs))
		for k, v := range s.cfg.Userbot.LastMsgIDs {
			cp.Userbot.LastMsgIDs[k] = v
		}
	}
	return cp
}

// Update mutates the config safely and persists it atomically.
func (s *Store) Update(fn func(*Config)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(&s.cfg)
	return s.saveLocked()
}

// EnsureAdmin checks whether userID is an admin, auto-binding the very first user if no admins exist yet.
func (s *Store) EnsureAdmin(userID int64) (authorized bool, newlyBound bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.cfg.AdminIDs) == 0 {
		s.cfg.AdminIDs = []int64{userID}
		if serr := s.saveLocked(); serr != nil {
			return false, false, serr
		}
		return true, true, nil
	}
	return containsInt64(s.cfg.AdminIDs, userID), false, nil
}

// IsAdmin reports whether userID is an authorized admin.
func (s *Store) IsAdmin(userID int64) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return containsInt64(s.cfg.AdminIDs, userID)
}

// PrimaryAdmin returns the first configured admin ID (owner), or 0 if none is bound yet.
func (s *Store) PrimaryAdmin() int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.cfg.AdminIDs) == 0 {
		return 0
	}
	return s.cfg.AdminIDs[0]
}

// IsOwner reports whether userID is the primary owner (first admin who started the bot).
func (s *Store) IsOwner(userID int64) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.cfg.AdminIDs) > 0 && s.cfg.AdminIDs[0] == userID
}

// AddAdmin grants admin access to userID and stores an optional display label.
func (s *Store) AddAdmin(userID int64, displayName string) (added bool, err error) {
	if userID <= 0 {
		return false, errors.New("некорректный Telegram User ID")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if displayName != "" {
		if s.cfg.AdminNames == nil {
			s.cfg.AdminNames = make(map[int64]string)
		}
		s.cfg.AdminNames[userID] = displayName
	}
	if containsInt64(s.cfg.AdminIDs, userID) {
		if displayName != "" {
			return false, s.saveLocked()
		}
		return false, nil
	}
	s.cfg.AdminIDs = append(s.cfg.AdminIDs, userID)
	if err := s.saveLocked(); err != nil {
		return false, err
	}
	return true, nil
}

// RemoveAdmin revokes admin access for userID. The primary owner (AdminIDs[0]) cannot be removed.
func (s *Store) RemoveAdmin(userID int64) (removed bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.cfg.AdminIDs) > 0 && s.cfg.AdminIDs[0] == userID {
		return false, errors.New("нельзя удалить главного администратора (владельца)")
	}
	out := make([]int64, 0, len(s.cfg.AdminIDs))
	for _, id := range s.cfg.AdminIDs {
		if id == userID {
			removed = true
			continue
		}
		out = append(out, id)
	}
	if !removed {
		return false, nil
	}
	s.cfg.AdminIDs = out
	if s.cfg.AdminNames != nil {
		delete(s.cfg.AdminNames, userID)
	}
	if err := s.saveLocked(); err != nil {
		return false, err
	}
	return true, nil
}

// RecordAdminName updates the cached human-readable name for an existing admin if it changed.
func (s *Store) RecordAdminName(userID int64, displayName string) {
	if userID == 0 || displayName == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !containsInt64(s.cfg.AdminIDs, userID) {
		return
	}
	if s.cfg.AdminNames != nil && s.cfg.AdminNames[userID] == displayName {
		return
	}
	if s.cfg.AdminNames == nil {
		s.cfg.AdminNames = make(map[int64]string)
	}
	s.cfg.AdminNames[userID] = displayName
	_ = s.saveLocked()
}

// RecordKnownChat adds or updates a discovered channel in KnownChats (capped at 25 entries).
func (s *Store) RecordKnownChat(ch ChannelRef) error {
	return s.Update(func(c *Config) {
		for i, k := range c.KnownChats {
			if k.ID == ch.ID {
				c.KnownChats[i] = ch
				return
			}
		}
		c.KnownChats = append([]ChannelRef{ch}, c.KnownChats...)
		if len(c.KnownChats) > 25 {
			c.KnownChats = c.KnownChats[:25]
		}
	})
}

// RemoveKnownChat deletes a channel from KnownChats (e.g. if the bot was removed).
func (s *Store) RemoveKnownChat(chatID int64) error {
	return s.Update(func(c *Config) {
		out := c.KnownChats[:0]
		for _, k := range c.KnownChats {
			if k.ID != chatID {
				out = append(out, k)
			}
		}
		c.KnownChats = out
	})
}

// LastSeenChannelMsg returns the last forwarded/polled MTProto message ID for channelID.
func (s *Store) LastSeenChannelMsg(channelID int64) int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.cfg.Userbot.LastMsgIDs == nil {
		return 0
	}
	return s.cfg.Userbot.LastMsgIDs[channelID]
}

// SetLastSeenChannelMsg persists the highest seen MTProto message ID for channelID.
func (s *Store) SetLastSeenChannelMsg(channelID int64, msgID int) error {
	return s.Update(func(c *Config) {
		if c.Userbot.LastMsgIDs == nil {
			c.Userbot.LastMsgIDs = make(map[int64]int)
		}
		if msgID > c.Userbot.LastMsgIDs[channelID] {
			c.Userbot.LastMsgIDs[channelID] = msgID
		}
	})
}

func (s *Store) saveLocked() error {
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(s.cfg, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, s.path)
}

func containsInt64(slice []int64, target int64) bool {
	for _, v := range slice {
		if v == target {
			return true
		}
	}
	return false
}
