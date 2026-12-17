// Copyright 2026 Brynko Technologies
// SPDX-License-Identifier: AGPL-3.0-only

package config

import (
	"encoding/json"
	"sort"
	"time"

	"github.com/Aadilkaifi/brynko-pulse/internal/duration"
	"github.com/Aadilkaifi/brynko-pulse/internal/traffic"
)

// Config is the validated, merged configuration.
type Config struct {
	Version    int    `json:"version"`
	ServerName string `json:"server_name"`
	// ServerAddress is how people reach the server, shown in alerts beside its name.
	ServerAddress string             `json:"server_address"`
	Defaults      Defaults           `json:"defaults"`
	Limits        Limits             `json:"limits"`
	API           API                `json:"api"`
	Channels      map[string]Channel `json:"channels"`
	Monitors      []Monitor          `json:"monitors"`
	Maintenance   []Maintenance      `json:"maintenance"`
	Watchdog      *Watchdog          `json:"watchdog,omitempty"`
	// Secrets is never printed or saved.
	Secrets Secrets `json:"-"`
}

// Defaults apply to every monitor that does not set its own value.
type Defaults struct {
	Severity string    `json:"severity,omitempty"`
	Notify   []string  `json:"notify,omitempty"`
	For      Duration  `json:"for,omitempty"`
	Cooldown Duration  `json:"cooldown,omitempty"`
	Interval Duration  `json:"interval,omitempty"`
	Flapping *Flapping `json:"flapping"`
}

// Flapping configures flapping detection. Nil means the defaults: 5 changes in 30 minutes.
type Flapping struct {
	Changes *int     `json:"changes"` // 0 turns it off
	Window  Duration `json:"window,omitempty"`
}

// FlapLimits returns the effective changes and window.
func (d Defaults) FlapLimits() (int, time.Duration) {
	changes, window := 5, 30*time.Minute
	if d.Flapping != nil {
		if d.Flapping.Changes != nil {
			changes = *d.Flapping.Changes
		}
		if d.Flapping.Window > 0 {
			window = d.Flapping.Window.D()
		}
	}
	return changes, window
}

// Maintenance is a weekly window during which alerts are held back.
type Maintenance struct {
	Name     string   `json:"name,omitempty"`
	Days     []string `json:"days,omitempty"`
	From     string   `json:"from,omitempty"`
	To       string   `json:"to,omitempty"`
	Timezone string   `json:"timezone,omitempty"`
	Monitors []string `json:"monitors,omitempty"`
}

// DefaultWatchdogURL is the brynko relay's check-in address.
const DefaultWatchdogURL = "https://devops.brynko.in/api/v1/pulse/checkin"

// Watchdog has pulse check in with the brynko relay every minute, so the relay
// can alert when the server goes silent. Off unless set.
type Watchdog struct {
	Key string `json:"key"` // ${NAME} reference to the relay key
	// Notify limits the alert to these brynko relay channels; empty: every brynko relay
	// channel. The relay sends the alert, so only its own channels can carry it.
	Notify []string `json:"notify,omitempty"`
	// Media is how the relay tells them: "email", "whatsapp". Empty: both. Someone who wants
	// the alert by email only keeps WhatsApp numbers on the channel for other alerts.
	Media []string `json:"media,omitempty"`
	URL   string   `json:"url,omitempty"`
}

// Sends reports whether the watchdog alerts by this medium ("email" or "whatsapp").
func (w Watchdog) Sends(medium string) bool {
	if len(w.Media) == 0 {
		return true
	}
	for _, m := range w.Media {
		if m == medium {
			return true
		}
	}
	return false
}

// Endpoint is where pulse checks in.
func (w Watchdog) Endpoint() string {
	if w.URL != "" {
		return w.URL
	}
	return DefaultWatchdogURL
}

// WatchdogRecipients returns who the relay alerts: the email addresses and
// WhatsApp numbers of the brynko relay channels the watchdog names, or of every
// brynko relay channel when it names none. The relay sends this alert itself (the
// server is silent), so it goes through the relay's own channels only; any other
// channel named is skipped.
func (c *Config) WatchdogRecipients() (emails, whatsapp, skipped []string) {
	if c.Watchdog == nil {
		return nil, nil, nil
	}
	ids := c.Watchdog.Notify
	if len(ids) == 0 {
		ids = c.RelayChannels()
	}
	seen := map[string]bool{}
	add := func(list *[]string, items []string) {
		for _, v := range items {
			if !seen[v] {
				seen[v] = true
				*list = append(*list, v)
			}
		}
	}
	for _, id := range ids {
		ch, ok := c.Channels[id]
		switch {
		case ok && ch.Type == "brynko":
			add(&emails, ch.Email)
			add(&whatsapp, ch.WhatsApp)
		default:
			skipped = append(skipped, id)
		}
	}
	// Only the media chosen. With none of them left the relay emails the account, so the
	// alert is never lost; the app says so where the media are chosen.
	if !c.Watchdog.Sends("email") {
		emails = nil
	}
	if !c.Watchdog.Sends("whatsapp") {
		whatsapp = nil
	}
	return emails, whatsapp, skipped
}

// RelayChannels lists the brynko relay channels by name, sorted.
func (c *Config) RelayChannels() []string {
	var ids []string
	for id, ch := range c.Channels {
		if ch.Type == "brynko" {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

// Limits bound how much pulse sends and keeps.
type Limits struct {
	MaxAlertsPerMinute int `json:"max_alerts_per_minute"`
	CommandOutputBytes int `json:"command_output_bytes"`
	// MaxHealsPerHour caps self-healing attempts across all monitors of the server.
	MaxHealsPerHour int `json:"max_heals_per_hour"`
}

// API configures the local API.
type API struct {
	Enabled bool `json:"enabled"`
}

// Channel is one alert destination. Only the fields for its Type are set.
type Channel struct {
	Type        string `json:"type"`
	MinSeverity string `json:"min_severity,omitempty"`

	Host     string   `json:"host,omitempty"`
	Port     int      `json:"port,omitempty"`
	TLS      string   `json:"tls,omitempty"`
	Username string   `json:"username,omitempty"`
	Password string   `json:"password,omitempty"`
	From     string   `json:"from,omitempty"`
	To       []string `json:"to,omitempty"`

	PhoneNumberID string `json:"phone_number_id,omitempty"`
	AccessToken   string `json:"access_token,omitempty"`
	Template      string `json:"template,omitempty"`
	Language      string `json:"language,omitempty"`

	BotToken   string `json:"bot_token,omitempty"`
	ChatID     string `json:"chat_id,omitempty"`
	WebhookURL string `json:"webhook_url,omitempty"`

	URL     string   `json:"url,omitempty"`
	Secret  string   `json:"secret,omitempty"`
	Timeout Duration `json:"timeout,omitempty"`

	APIKey   string   `json:"api_key,omitempty"`
	WhatsApp []string `json:"whatsapp,omitempty"`
	Email    []string `json:"email,omitempty"`
}

// Monitor is one thing to watch. Only the fields for its Type are set.
type Monitor struct {
	ID        string   `json:"id"`
	Type      string   `json:"type"`
	Name      string   `json:"name,omitempty"`
	Enabled   *bool    `json:"enabled,omitempty"`
	Interval  Duration `json:"interval,omitempty"`
	AlertWhen string   `json:"alert_when,omitempty"`
	ClearWhen string   `json:"clear_when,omitempty"`
	For       Duration `json:"for,omitempty"`
	Severity  string   `json:"severity,omitempty"`
	Notify    []string `json:"notify,omitempty"`
	Cooldown  Duration `json:"cooldown,omitempty"`

	Path            string          `json:"path,omitempty"`
	Service         string          `json:"service,omitempty"`
	Container       string          `json:"container,omitempty"`
	Match           string          `json:"match,omitempty"`
	Host            string          `json:"host,omitempty"`
	Port            int             `json:"port,omitempty"`
	Timeout         Duration        `json:"timeout,omitempty"`
	URL             string          `json:"url,omitempty"`
	Method          string          `json:"method,omitempty"`
	ExpectStatus    json.RawMessage `json:"expect_status,omitempty"`
	BodyContains    string          `json:"body_contains,omitempty"`
	JSONPath        string          `json:"json_path,omitempty"`
	JSONExpect      string          `json:"json_expect,omitempty"`
	FollowRedirects *bool           `json:"follow_redirects,omitempty"`
	File            string          `json:"file,omitempty"`
	Source          *LogSource      `json:"source,omitempty"`
	Pattern         string          `json:"pattern,omitempty"`
	Window          Duration        `json:"window,omitempty"`
	Run             []string        `json:"run,omitempty"`
	Parse           string          `json:"parse,omitempty"`
	ExpectEvery     Duration        `json:"expect_every,omitempty"`
	Grace           Duration        `json:"grace,omitempty"`
	Format          *traffic.Format `json:"format,omitempty"`
	Ignore          []string        `json:"ignore,omitempty"`
	MinRequests     int             `json:"min_requests,omitempty"`
	Engine          string          `json:"engine,omitempty"`
	User            string          `json:"user,omitempty"`
	Password        string          `json:"password,omitempty"` // ${NAME} reference
	Database        string          `json:"database,omitempty"`
	Query           string          `json:"query,omitempty"`
	Key             string          `json:"key,omitempty"`

	// Heal is what pulse does by itself when the monitor fails. Nil: nothing.
	Heal *Heal `json:"heal,omitempty"`

	// SourceFile is the config file the monitor came from, for messages.
	SourceFile string `json:"-"`
}

// Heal modes.
const (
	HealOff  = "off"  // the rule is kept but does nothing
	HealAsk  = "ask"  // pulse prepares the fix and waits for a person to approve it
	HealAuto = "auto" // pulse runs the fix by itself, a limited number of times
)

// Heal step kinds, for the catalog.
const (
	StepRestartService   = "restart_service"
	StepRestartContainer = "restart_container"
	StepRun              = "run"
)

// Heal is what pulse does when a monitor fails: ordered steps, run by itself
// (auto) or after a person approves them (ask).
type Heal struct {
	Mode     string     `json:"mode,omitempty"`
	Steps    []HealStep `json:"steps"`
	OnlyIfOK []string   `json:"only_if_ok,omitempty"` // monitors that must be OK, else the cause is likely there
	Timeout  Duration   `json:"timeout,omitempty"`    // how long all steps together may take
	Attempts int        `json:"attempts,omitempty"`
	Within   Duration   `json:"within,omitempty"` // Attempts counts automatic tries within this long
	Verify   Duration   `json:"verify,omitempty"` // how long to wait for the monitor to be OK again
}

// HealStep is one step of a fix. Exactly one field is set.
type HealStep struct {
	RestartService   []string `json:"restart_service,omitempty"`
	RestartContainer []string `json:"restart_container,omitempty"`
	Run              []string `json:"run,omitempty"` // the program and its arguments, never a shell
}

// Effective returns the heal rule with defaults filled in.
func (h Heal) Effective() Heal {
	if h.Mode == "" {
		h.Mode = HealAsk
	}
	if h.Attempts == 0 {
		h.Attempts = 3
	}
	if h.Within == 0 {
		h.Within = Duration(time.Hour)
	}
	if h.Verify == 0 {
		h.Verify = Duration(2 * time.Minute)
	}
	if h.Timeout == 0 {
		h.Timeout = Duration(90 * time.Second)
	}
	return h
}

// HealSteps lists the step kinds a monitor type may use. A fix helps when the
// problem comes from something pulse can restart or a program can repair; it
// cannot renew a certificate, refresh a file or make a job check in, so those
// types have none.
func HealSteps(monitorType string) []string {
	switch monitorType {
	case "ssl", "file", "heartbeat":
		return nil
	}
	return []string{StepRestartService, StepRestartContainer, StepRun}
}

// HealServices lists the services this monitor's fix restarts, which needs a
// right the service account does not have by default. Empty when it is off.
func (m Monitor) HealServices() []string {
	if !m.IsEnabled() || m.Heal == nil || m.Heal.Effective().Mode == HealOff {
		return nil
	}
	var out []string
	for _, s := range m.Heal.Steps {
		out = append(out, s.RestartService...)
	}
	return out
}

// LogSource names where a log or traffic monitor reads from.
type LogSource struct {
	File      string  `json:"file,omitempty"`
	Journal   *string `json:"journal"`
	EventLog  string  `json:"eventlog"`
	Container string  `json:"container,omitempty"` // traffic only
}

// IsEnabled reports whether the monitor should run.
func (m Monitor) IsEnabled() bool { return m.Enabled == nil || *m.Enabled }

// DisplayName is the name used in alerts.
func (m Monitor) DisplayName() string {
	if m.Name != "" {
		return m.Name
	}
	return m.ID
}

// Effective returns the monitor with defaults applied.
func (m Monitor) Effective(d Defaults) Monitor {
	if m.Interval == 0 {
		m.Interval = d.Interval
	}
	if m.Interval == 0 {
		m.Interval = Duration(30 * time.Second)
	}
	if m.For == 0 {
		m.For = d.For
	}
	if m.Cooldown == 0 {
		m.Cooldown = d.Cooldown
	}
	if m.Cooldown == 0 {
		m.Cooldown = Duration(15 * time.Minute)
	}
	if m.Severity == "" {
		m.Severity = d.Severity
	}
	if m.Severity == "" {
		m.Severity = "warning"
	}
	if m.Notify == nil {
		m.Notify = d.Notify
	}
	return m
}

// Duration is a time.Duration written as 30s, 5m, 2h, 1d or combinations like 1h30m.
type Duration time.Duration

// D returns the value as a time.Duration.
func (d Duration) D() time.Duration { return time.Duration(d) }

// ParseDuration parses the config duration format.
func ParseDuration(s string) (Duration, error) {
	d, err := duration.Parse(s)
	return Duration(d), err
}

// UnmarshalJSON reads the config duration format.
func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	v, err := ParseDuration(s)
	*d = v
	return err
}

// MarshalJSON writes the duration in Go's notation.
func (d Duration) MarshalJSON() ([]byte, error) {
	return json.Marshal(duration.Format(time.Duration(d)))
}
