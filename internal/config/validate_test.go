// Copyright 2026 Brynko Technologies
// SPDX-License-Identifier: AGPL-3.0-only

package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const validPulse = "version: 1\nserver_name: web-1\ndefaults:\n  notify: [mail]\n"
const validChannels = `channels:
  mail:
    type: smtp
    host: smtp.example.com
    from: a@example.com
    to: [b@example.com]
    password: ${PULSE_TEST_PASSWORD}
`
const validMonitors = `monitors:
  - id: disk
    type: disk
    path: /
    alert_when: used_percent > 85
`

func writeConfig(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func base(overrides map[string]string) map[string]string {
	files := map[string]string{
		PulseFile:              validPulse,
		ChannelsFile:           validChannels,
		"monitors/system.yaml": validMonitors,
	}
	for k, v := range overrides {
		if v == "" {
			delete(files, k)
		} else {
			files[k] = v
		}
	}
	return files
}

func TestValidate(t *testing.T) {
	t.Setenv("PULSE_TEST_PASSWORD", "x")

	tests := []struct {
		name     string
		files    map[string]string
		wantErr  string // substring of an error message; empty means valid
		wantFile string
		wantLine int
		wantWarn string
		wantNot  string // no error may contain this
	}{
		{name: "valid", files: base(nil)},
		{name: "missing pulse.yaml", files: base(map[string]string{PulseFile: ""}), wantErr: "pulse.yaml is missing", wantFile: PulseFile},
		{name: "unknown field", files: base(map[string]string{PulseFile: validPulse + "sever_name: x\n"}), wantErr: "unknown field: sever_name", wantLine: 5},
		{name: "valid fields not reported when branch fails", files: base(map[string]string{ChannelsFile: strings.Replace(validChannels, "${PULSE_TEST_PASSWORD}", "hunter2", 1)}), wantErr: "secrets.env", wantNot: "unknown field"},
		{name: "a secret written out is not repeated", files: base(map[string]string{ChannelsFile: strings.Replace(validChannels, "${PULSE_TEST_PASSWORD}", "hunter2", 1)}), wantErr: "Secrets are never written here", wantNot: "hunter2"},
		{name: "literal secret rejected", files: base(map[string]string{ChannelsFile: strings.Replace(validChannels, "${PULSE_TEST_PASSWORD}", "hunter2", 1)}), wantErr: "secrets.env", wantFile: ChannelsFile, wantLine: 7},
		{name: "bad condition", files: base(map[string]string{"monitors/system.yaml": strings.Replace(validMonitors, "used_percent > 85", "used percent is high", 1)}), wantErr: "One comparison", wantLine: 5},
		{name: "disk needs path", files: base(map[string]string{"monitors/system.yaml": strings.Replace(validMonitors, "    path: /\n", "", 1)}), wantErr: "missing required field: path"},
		{name: "wrong monitor type", files: base(map[string]string{"monitors/system.yaml": strings.Replace(validMonitors, "type: disk", "type: dsk", 1)}), wantErr: "must be one of"},
		{name: "command must be a list", files: base(map[string]string{"monitors/x.yaml": "monitors:\n  - id: q\n    type: command\n    run: \"echo hi\"\n    alert_when: exit_code != 0\n"}), wantErr: "want array"},
		{name: "field from another type", files: base(map[string]string{"monitors/x.yaml": "monitors:\n  - id: m\n    type: memory\n    path: /\n    alert_when: used_percent > 90\n"}), wantErr: "path"},
		{name: "brynko needs a destination", files: base(map[string]string{ChannelsFile: validChannels + "  relay:\n    type: brynko\n    api_key: ${PULSE_TEST_PASSWORD}\n"}), wantErr: "missing required field"},
		{name: "duplicate monitor id", files: base(map[string]string{"monitors/other.yaml": validMonitors}), wantErr: `monitor id "disk" is already used`},
		{name: "unknown channel", files: base(map[string]string{"monitors/x.yaml": "monitors:\n  - id: m\n    type: memory\n    alert_when: used_percent > 90\n    notify: [pager]\n"}), wantErr: `channel "pager" is not defined`},
		{name: "unknown default channel", files: base(map[string]string{PulseFile: "version: 1\nserver_name: web-1\ndefaults:\n  notify: [pager]\n"}), wantErr: `channel "pager" is not defined`, wantFile: PulseFile},
		{name: "aliases rejected", files: base(map[string]string{PulseFile: "version: 1\nserver_name: &n web-1\nx: *n\n"}), wantErr: "anchors and aliases"},
		{name: "duplicate key", files: base(map[string]string{PulseFile: "version: 1\nversion: 1\nserver_name: a\n"}), wantErr: `"version" is defined twice`, wantLine: 2},
		{name: "empty file", files: base(map[string]string{ChannelsFile: "   \n"}), wantErr: "file is empty"},
		{name: "two documents", files: base(map[string]string{PulseFile: validPulse + "---\nversion: 1\n"}), wantErr: "only one YAML document"},
		{name: "yaml syntax error", files: base(map[string]string{PulseFile: "version: 1\nserver_name: [a\n"}), wantErr: "did not find expected"},
		{name: "wrong config version", files: base(map[string]string{PulseFile: strings.Replace(validPulse, "version: 1", "version: 2", 1)}), wantErr: "value must be 1"},
		{name: "no monitors warns", files: base(map[string]string{"monitors/system.yaml": ""}), wantWarn: "no monitors are configured"},
		{name: "unset env warns", files: base(map[string]string{ChannelsFile: strings.Replace(validChannels, "PULSE_TEST_PASSWORD", "PULSE_NOT_SET_ANYWHERE", 1)}), wantWarn: "PULSE_NOT_SET_ANYWHERE is not set"},
		{name: "json_expect valid", files: base(map[string]string{"monitors/x.yaml": "monitors:\n  - id: api\n    type: http\n    url: https://api.example.com/health\n    json_path: data.status\n    json_expect: == ok\n"})},
		{name: "json_expect needs json_path", files: base(map[string]string{"monitors/x.yaml": "monitors:\n  - id: api\n    type: http\n    url: https://a.example.com\n    json_expect: == ok\n"}), wantErr: "set json_path too"},
		{name: "json_expect text with >", files: base(map[string]string{"monitors/x.yaml": "monitors:\n  - id: api\n    type: http\n    url: https://api.example.com/health\n    json_path: data.status\n    json_expect: \"> ok\"\n"}), wantErr: "only be compared with == or !="},
		{name: "json_expect without comparison", files: base(map[string]string{"monitors/x.yaml": "monitors:\n  - id: api\n    type: http\n    url: https://api.example.com/health\n    json_path: data.status\n    json_expect: ok\n"}), wantErr: "as a comparison"},
		{name: "no channels warns", files: base(map[string]string{PulseFile: "version: 1\nserver_name: web-1\n"}), wantWarn: "alerts go nowhere"},
		{name: "heal steps on a service", files: base(map[string]string{"monitors/x.yaml": "monitors:\n  - id: web\n    type: service\n    service: nginx\n    heal:\n      mode: auto\n      steps:\n        - restart_service: [php8.3-fpm, nginx]\n        - restart_container: [api]\n      attempts: 2\n      within: 30m\n      verify: 1m\n"})},
		{name: "heal on a website with a dependency", files: base(map[string]string{"monitors/x.yaml": "monitors:\n  - id: db\n    type: port\n    port: 3306\n  - id: site\n    type: http\n    url: https://example.com\n    heal:\n      steps:\n        - restart_service: [php8.3-fpm]\n      only_if_ok: [db]\n"})},
		{name: "heal run", files: base(map[string]string{"monitors/x.yaml": "monitors:\n  - id: q\n    type: command\n    run: [/usr/local/bin/depth]\n    parse: number\n    alert_when: value > 10\n    heal:\n      mode: ask\n      steps:\n        - run: [/usr/local/bin/drain, --all]\n      timeout: 5m\n"})},
		{name: "heal cannot fix a certificate", files: base(map[string]string{"monitors/x.yaml": "monitors:\n  - id: cert\n    type: ssl\n    host: example.com\n    heal:\n      steps:\n        - run: [/usr/bin/true]\n"}), wantErr: "ssl monitors cannot have heal"},
		{name: "heal needs steps", files: base(map[string]string{"monitors/x.yaml": "monitors:\n  - id: m\n    type: memory\n    alert_when: used_percent > 90\n    heal:\n      mode: auto\n"}), wantErr: "missing required field: steps"},
		{name: "heal step is one thing", files: base(map[string]string{"monitors/x.yaml": "monitors:\n  - id: web\n    type: service\n    service: nginx\n    heal:\n      steps:\n        - restart_service: [nginx]\n          run: [/bin/true]\n"}), wantErr: "each step does one thing"},
		{name: "heal run is never a shell string", files: base(map[string]string{"monitors/x.yaml": "monitors:\n  - id: m\n    type: memory\n    alert_when: used_percent > 90\n    heal:\n      steps:\n        - run: rm -rf /tmp/x\n"}), wantErr: "want array"},
		{name: "heal mode is known", files: base(map[string]string{"monitors/x.yaml": "monitors:\n  - id: web\n    type: service\n    service: nginx\n    heal:\n      mode: always\n      steps:\n        - restart_service: [nginx]\n"}), wantErr: "must be one of: off, ask, auto"},
		{name: "heal depends on a real monitor", files: base(map[string]string{"monitors/x.yaml": "monitors:\n  - id: web\n    type: service\n    service: nginx\n    heal:\n      steps:\n        - restart_service: [nginx]\n      only_if_ok: [mysql]\n"}), wantErr: `only_if_ok names "mysql", which is not a monitor`},
		{name: "heal does not depend on itself", files: base(map[string]string{"monitors/x.yaml": "monitors:\n  - id: web\n    type: service\n    service: nginx\n    heal:\n      steps:\n        - restart_service: [nginx]\n      only_if_ok: [web]\n"}), wantErr: "lists the monitor itself"},
		{name: "watchdog with the default channels", files: base(map[string]string{PulseFile: validPulse + "watchdog:\n  key: ${PULSE_BRYNKO_KEY}\n"})},
		{name: "watchdog key is a secret reference", files: base(map[string]string{PulseFile: validPulse + "watchdog:\n  key: abc123\n"}), wantErr: "Secrets are never written here"},
		{name: "watchdog names a real channel", files: base(map[string]string{PulseFile: validPulse + "watchdog:\n  key: ${K}\n  notify: [pager]\n"}), wantErr: `channel "pager" is not defined`},
		{name: "watchdog goes through relay channels only", files: base(map[string]string{
			PulseFile:    validPulse + "watchdog:\n  key: ${K}\n  notify: [mail, tg]\n",
			ChannelsFile: validChannels + "  tg:\n    type: telegram\n    bot_token: ${PULSE_TEST_PASSWORD}\n    chat_id: \"1\"\n"}),
			wantWarn: "the dead-server alert goes through brynko relay channels only: mail, tg will not be told"},
		{name: "watchdog with nobody to tell", files: base(map[string]string{PulseFile: "version: 1\nserver_name: web-1\nwatchdog:\n  key: ${K}\n"}),
			wantWarn: "no brynko relay channel has an email address or WhatsApp number, so the brynko relay emails the account"},
		{name: "watchdog by email only", files: base(map[string]string{PulseFile: validPulse + "watchdog:\n  key: ${K}\n  media: [email]\n"})},
		{name: "watchdog media are email or whatsapp", files: base(map[string]string{PulseFile: validPulse + "watchdog:\n  key: ${K}\n  media: [sms]\n"}), wantErr: "must be one of"},
		{name: "watchdog url is https", files: base(map[string]string{PulseFile: validPulse + "watchdog:\n  key: ${K}\n  url: http://relay.example.com\n"}), wantErr: "an https:// address"},
		{name: "heal attempts are bounded", files: base(map[string]string{"monitors/x.yaml": "monitors:\n  - id: web\n    type: service\n    service: nginx\n    heal:\n      steps:\n        - restart_service: [nginx]\n      attempts: 50\n"}), wantErr: "maximum"},
		{name: "heal unknown field", files: base(map[string]string{"monitors/x.yaml": "monitors:\n  - id: web\n    type: service\n    service: nginx\n    heal:\n      action: restart\n      steps:\n        - restart_service: [nginx]\n"}), wantErr: "unknown field: action"},
	}

	traffic := "monitors:\n  - id: t\n    type: traffic\n    source: {file: /var/log/nginx/shop.log}\n" +
		"    format: {v: 1, kind: fields, time: {at: 3}, request: {at: 4}, status: {at: 5}, took: {at: -1}}\n"
	database := "monitors:\n  - id: db\n    type: database\n    engine: postgres\n    user: pulse_read\n    password: ${PULSE_TEST_PASSWORD}\n"
	for _, c := range []struct{ name, text, wantErr, wantNot string }{
		{"traffic, window too short", traffic + "    window: 8s\n", "window: must be at least 1m", ""},
		{"traffic", traffic + "    ignore: [/health]\n    window: 10m\n    min_requests: 5\n    alert_when: slow_ms > 2000\n", "", ""},
		{"traffic from a container", strings.Replace(traffic, "file: /var/log/nginx/shop.log", "container: shop-web", 1), "", ""},
		{"traffic needs a format", "monitors:\n  - id: t\n    type: traffic\n    source: {file: /x}\n", "missing required field: format", ""},
		{"traffic has one source", strings.Replace(traffic, "{file: /var/log/nginx/shop.log}", "{file: /x, container: y}", 1), "maxProperties", ""},
		{"traffic source is not the journal", strings.Replace(traffic, "file: /var/log/nginx/shop.log", "journal: nginx", 1), "unknown field: journal", ""},
		{"traffic format is checked", strings.Replace(traffic, "time: {at: 3}, ", "", 1), "format: the log needs at least a time and a status", ""},
		{"traffic format from a newer version", strings.Replace(traffic, "v: 1", "v: 2", 1), "value must be 1", ""},
		{"traffic response times need a place", strings.Replace(traffic, ", took: {at: -1}", "", 1) + "    alert_when: slow_ms > 10\n", "slow_ms needs the response time", ""},
		{"database", database + "    host: 127.0.0.1\n    port: 5432\n    database: shop\n    query: \"SELECT count(*) FROM orders;\"\n    alert_when: value > 10\n", "", ""},
		{"database password is a reference", strings.Replace(database, "${PULSE_TEST_PASSWORD}", "hunter2", 1), "Secrets are never written here", "hunter2"},
		{"database query reads", database + "    query: DELETE FROM orders\n", "query: the query must start with SELECT or WITH", ""},
		{"database needs a user", "monitors:\n  - id: db\n    type: database\n    engine: mysql\n", "missing required field: user", ""},
		{"database key is for redis", database + "    key: queue\n", "key: only redis has keys", ""},
		{"redis", "monitors:\n  - id: q\n    type: database\n    engine: redis\n    database: \"0\"\n    key: queues:default\n    alert_when: value > 100\n", "", ""},
		{"redis has no query", "monitors:\n  - id: q\n    type: database\n    engine: redis\n    query: SELECT 1\n", "query: redis has no queries", ""},
	} {
		tests = append(tests, struct {
			name     string
			files    map[string]string
			wantErr  string
			wantFile string
			wantLine int
			wantWarn string
			wantNot  string
		}{name: c.name, files: base(map[string]string{"monitors/x.yaml": c.text}), wantErr: c.wantErr, wantNot: c.wantNot})
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res := Validate(writeConfig(t, tc.files))
			if tc.wantErr == "" {
				if !res.OK() {
					t.Fatalf("expected valid, got errors: %+v", res.Errors)
				}
			} else {
				found := false
				for _, is := range res.Errors {
					if strings.Contains(is.Message, tc.wantErr) {
						found = true
						if tc.wantFile != "" && is.File != tc.wantFile {
							t.Errorf("file = %q, want %q", is.File, tc.wantFile)
						}
						if tc.wantLine != 0 && is.Line != tc.wantLine {
							t.Errorf("line = %d, want %d", is.Line, tc.wantLine)
						}
					}
				}
				if !found {
					t.Fatalf("no error containing %q; got %+v", tc.wantErr, res.Errors)
				}
			}
			for _, is := range res.Errors {
				if tc.wantNot != "" && strings.Contains(is.Message, tc.wantNot) {
					t.Errorf("unexpected error: %+v", is)
				}
			}
			if tc.wantWarn != "" {
				found := false
				for _, is := range res.Warnings {
					if strings.Contains(is.Message, tc.wantWarn) {
						found = true
					}
				}
				if !found {
					t.Fatalf("no warning containing %q; got %+v", tc.wantWarn, res.Warnings)
				}
			}
		})
	}
}

// The examples are the starter config: valid, and the only warnings are the
// ones that tell a new user to add a channel.
func TestExamplesAreValid(t *testing.T) {
	res := Validate(filepath.Join("..", "..", "examples"))
	if !res.OK() {
		t.Fatalf("examples/ has errors: %+v", res.Errors)
	}
	for _, w := range res.Warnings {
		if !strings.Contains(w.Message, "alerts go nowhere") {
			t.Fatalf("unexpected warning: %+v", w)
		}
	}
}

func TestErrorsAreNeverNil(t *testing.T) {
	res := Validate(writeConfig(t, base(nil)))
	if res.Errors == nil || res.Warnings == nil {
		t.Fatal("Errors and Warnings must be empty slices, not nil, so --json prints []")
	}
}
