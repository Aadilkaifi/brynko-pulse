# Monitors

A monitor measures one thing and produces named **values**. Its `alert_when` condition compares one
value, for example `used_percent > 85`. Many types have a default condition, so the shortest monitor
is just an id and a type. Every field of every type is listed in the
[configuration reference](config-reference.md).

The quickest way to add one is `pulse add` (see `pulse add -h`), or let `pulse discover` suggest
monitors for what runs on the server. Tools read the same list of types and values from
`pulse schema` (`x-types`), and what the server has to watch from `pulse suggest`. To see what a monitor measures right now:

```sh
sudo pulse test monitor <id>
```

Conditions compare numbers (`> < >= <= == !=`), durations (`age > 1d`), true/false values
(`running == 0` means not running) and text (`state == "failed"`). See
[Configuration](configuration.md#conditions).

## Fields every monitor has

| Field | What it does |
|---|---|
| `id` | Unique name, used by `status`, `history`, silences and `ping` |
| `type` | One of the types below |
| `name` | Shown in alerts and lists; the id when empty |
| `enabled` | `false` keeps the monitor in its file without checking it |
| `alert_when` | The comparison that means something is wrong; many types have a default |
| `clear_when` | When the problem counts as over; by default when `alert_when` is no longer true |
| `for` | How long a problem must last before alerting |
| `severity` | `info`, `warning` or `critical` |
| `notify` | Channels to tell; `defaults.notify` when empty |
| `cooldown` | How often to repeat the alert while the problem lasts |
| `interval` | How often to measure; changes to services, containers, files and logs are also noticed at once |

Empty fields take the values under `defaults` in `pulse.yaml` (see
[Configuration](configuration.md#defaults)).

## `disk`

Space on the filesystem that holds `path`.

- **Values:** `used_percent`, `free_gb`, `free_bytes`, `total_bytes`, and on Linux `inodes_used_percent`.
- **No default condition.**

```yaml
- id: data-disk
  type: disk
  path: /data            # on Windows: 'D:\'
  alert_when: used_percent > 85
  clear_when: used_percent < 80
```

## `memory`

- **Values:** `used_percent`, `available_gb`, `available_bytes`, `total_bytes`.
- **No default condition.** Example: `alert_when: used_percent > 90`.

## `swap`

Swap on Linux, the page file on Windows.

- **Values:** `used_percent`, `used_bytes`, `total_bytes`.
- **No default condition.** Example: `alert_when: used_percent > 80`.

## `cpu`

Usage across all cores, measured between two checks.

- **Values:** `used_percent`.
- **No default condition.** Example: `alert_when: used_percent > 95` with `for: 5m`.

## `load`

The load average (Linux only).

- **Values:** `load1`, `load5`, `load15`, `per_cpu` (`load1` divided by the number of cores).
- **No default condition.** Example: `alert_when: per_cpu > 2`.

## `service`

A systemd unit on Linux, a Windows Service on Windows. Changes are noticed as they happen.

- **Values:** `active`, `state` (for example `running`, `failed`, `stopped`), and on Linux `restarts`.
- **Default condition:** `active == 0`.

```yaml
- id: web
  type: service
  service: nginx
```

## `process`

Processes whose name equals `match` (or, on Linux, whose command line contains it).

- **Values:** `count`.
- **Default condition:** `count == 0`.

## `container`

A Docker container, Linux only. Container events are noticed as they happen. `pulse install`
gives the service Docker access unless you install with `--no-docker` (see [Install](install.md)).

- **Values:** `running`, `state`, `restarts`, `exit_code`, `oom_killed`, and `health` when the
  container has a health check.
- **Default condition:** `running == 0`.

## `port`

Whether a TCP port accepts connections. pulse connects and closes at once, without speaking the
service's protocol. Web servers accept that quietly, but databases, SSH and brokers (MySQL,
PostgreSQL, Redis, MongoDB and similar) log each such connection as a failed client, and MySQL can
even block the address after enough of them. Watch those with a `service` or `container` monitor
instead. `pulse discover` suggests port checks only for web ports (80 and 443).

- **Values:** `open`, `latency_ms`.
- **Default condition:** `open == 0`. `host` defaults to `127.0.0.1`.

## `http`

A web address. Redirects are followed unless `follow_redirects: false`.

- **Values:** `ok`, `status`, `latency_ms`, `body_match` (when `body_contains` is set),
  `json_found` and `json_value` (when `json_path` is set), `json_match` (when `json_expect` is set),
  `error`.
- **Default condition:** `ok == 0`. `ok` means the status is 2xx or 3xx, or one of
  `expect_status`, the body contains `body_contains` when set, and the JSON field matches
  `json_expect` when set.

To check what an API answers, give `json_path`: the field to read, with dots between keys and a
number for a list item (`status`, `data.state`, `items.0.name`), and `json_expect`: the value it
must have, as a comparison (`== ok`, `!= error`, `> 0`). A number is compared as a number, text with
`==` or `!=` only. Quote the whole comparison when it starts with `>` or `<`
(`json_expect: "> 0"`): YAML reads a bare `>` as the start of a text block. The default condition then alerts on a wrong status, a missing field or another
value alike, and the alert says which (`JSON field is "degraded"`):

```yaml
- id: api-health
  type: http
  url: https://api.example.com/health
  json_path: data.status
  json_expect: == ok
```

Without `json_expect`, the value is still read: `json_value` (a number or text) and `json_found`
can be used in `alert_when` like any other value.

```yaml
- id: site
  type: http
  url: https://example.com/health
  expect_status: 200
  body_contains: '"status":"ok"'
```

## `ssl`

A TLS certificate, from a server (`host`, port 443 by default) or a file (`file`).

- **Values:** `days_left`, `valid`.
- **Default condition:** `days_left < 14`.

## `log`

Lines that match `pattern` (a regular expression) in a log, counted over `window` (default 1m).

- **Sources:** `file: /var/log/app.log` (followed from its end; rotation is handled),
  `journal: nginx` (a systemd unit; empty means the whole journal), `eventlog: Application`
  (a Windows Event Log channel; `Security` needs Administrator rights).
- **Values:** `matches`, `last_line`.
- **Default condition:** `matches > 0`.

```yaml
- id: app-errors
  type: log
  source: { file: /var/log/myapp/error.log }
  pattern: "ERROR|FATAL"
  window: 1m
  alert_when: matches > 20
```

For Windows events, the line matched is `provider=<name> id=<event id> level=<level> <data>`, so
`pattern: "id=7034"` catches a service that stopped unexpectedly.

## `file`

A file's age and size. Changes are noticed within two seconds.

- **Values:** `exists`, `age` (seconds since it changed), `size_bytes`.
- **No default condition.** Example: `alert_when: age > 26h` for a nightly backup.

## `command`

Runs a program you choose. `run` is a list (program first, then arguments) and is never passed
through a shell. Output is capped and the command has a timeout.

On Linux the program always runs as the `brynko-pulse` account, with a minimal environment, even
when you test it with `sudo pulse test monitor` or `sudo pulse config set --dry-run`. Give that
account any rights the check needs, rather than running pulse as root. On Windows the service runs
checks as its own account, and `pulse test` runs them as the user who started it.

- **Values:** `exit_code`; with `parse: text` also `text`; with `parse: number` also `value` (the
  output must start with a number).
- **Default condition:** `exit_code != 0`.

```yaml
- id: queue-depth
  type: command
  run: ["/usr/local/bin/queue-depth"]
  parse: number
  alert_when: value > 1000
```

## `heartbeat`

Alerts when a job stops checking in. The job runs `pulse ping <id>` each time it finishes.

- **Values:** `age` (seconds since the last ping), `late`.
- **Default condition:** `late == 1`: no ping for longer than `expect_every` plus `grace`.

```yaml
- id: nightly-backup
  type: heartbeat
  expect_every: 1d
  grace: 1h
```

```sh
# at the end of the backup script, run as root or as a member of the brynko-pulse group
pulse ping nightly-backup
```

## `traffic`

Requests, errors and response times, read from a web server's access log. pulse follows the log as
the `log` monitor does (rotation is handled) and adds up the requests of the last minutes.

- **Sources:** `file: /var/log/nginx/shop.log`, or `container: shop-web` for a container that writes
  its requests to its own log (Linux only, through Docker, like container monitors).
- **Values:** `requests_per_min`, `requests` (in the window), `errors` (answered with 500 or above),
  `error_pct` (their share), `typical_ms` (half of the requests are faster) and `slow_ms` (95 of 100
  are faster). The last two need a response time in the log (`took`).
- **Default condition:** `error_pct > 5`.

```yaml
- id: shop-traffic
  type: traffic
  source: { file: /var/log/nginx/shop.log }
  format:                              # nginx's usual "combined" line, with the response time added at the end
    v: 1
    kind: fields
    time: { at: 3, as: clf }
    request: { at: 4 }
    status: { at: 5 }
    took: { at: -1, unit: s }
  ignore: ["/health", "/images/*"]     # optional: these do not count
  window: 5m                           # optional: what the values cover
  min_requests: 20                     # optional
  alert_when: error_pct > 2
  for: 5m
```

`format` says where the values are in a line. `kind: fields` counts values from 0; with spaces
between them, a `"quoted"` or `[bracketed]` value is one value. `kind: json` takes the names of the
fields (`key`), and `kind: w3c` is the form IIS writes. Every field of it is in the
[configuration reference](config-reference.md#logformat). To see whether it fits the log, run
`sudo pulse test monitor <id>`: it reads the last lines of the file.

With fewer than `min_requests` in the window, `error_pct`, `typical_ms` and `slow_ms` are not
judged, since one error in three requests says little. The monitor then counts as well and says why.
`requests` and `requests_per_min` are always judged, once pulse has followed the log for a whole
window.

When `error_pct` or `errors` alerts, the message names up to five pages with the most errors. A page
is a path without its query, in which numbers, IDs and tokens are replaced by `*`
(`/orders/48213` is `/orders/*`). pulse never stores, logs or sends a visitor's address, a query
string or a line of the log.

Web server logs are usually closed to other accounts. `sudo pulse install --logs` lets pulse read
them (see [Install](install.md#install-options)).

## `database`

A PostgreSQL, MySQL, MariaDB or Redis database: whether it answers, its connections, its
replication, and a number you choose. It needs a login, which you make for pulse and which should
only be able to read.

pulse asks with the engine's own client program: `psql`, `mysql` or `mariadb`, or `redis-cli`. It must
be on this server (packages `postgresql-client`, `mysql-client`, `mariadb-client`, `redis-tools` on
Debian and Ubuntu); the monitor says so when it is missing. The password goes to that program in its
environment, never in its arguments. Sessions are read-only and a statement may take 10 seconds.

- **Values:** `up`, `connections`, `connections_pct` (of the most the database allows), `value`, and on a
  replica `replicating` and `replica_delay_s` (seconds; `replica_delay_s > 5m` works too). `error` says
  why it does not answer.
- **Default condition:** `up == 0`. `host` defaults to `127.0.0.1` and `port` to the engine's usual port.

```yaml
- id: shop-db-2
  type: database
  engine: postgres                     # postgres, mysql, mariadb or redis
  host: 127.0.0.1
  user: pulse_read
  password: ${SHOP_DB_2_PASSWORD}      # set it with: sudo pulse secret set SHOP_DB_2_PASSWORD
  database: shop
  alert_when: replica_delay_s > 60

- id: waiting-orders
  type: database
  engine: mysql
  user: pulse_read
  password: ${SHOP_DB_PASSWORD}
  database: shop
  query: "SELECT count(*) FROM orders WHERE state = 'waiting'"
  alert_when: value > 500

- id: mail-queue
  type: database
  engine: redis
  password: ${REDIS_PASSWORD}
  key: queues:mail                     # a list or a stream; its length is the value
  alert_when: value > 1000
  for: 10m
```

`query` is one statement that starts with `SELECT` or `WITH` and gives one number, at most 2000
characters. It cannot hold comments, backslashes, `$` or `INTO`.

A login for pulse:

```sql
-- PostgreSQL; pg_monitor shows how a replica is connected
CREATE ROLE pulse_read LOGIN PASSWORD '...';
GRANT pg_monitor TO pulse_read;
GRANT SELECT ON orders TO pulse_read;  -- only what your query reads

-- MySQL and MariaDB; REPLICATION CLIENT shows the replication state. On MariaDB 10.5 and newer
-- that is SLAVE MONITOR
CREATE USER 'pulse_read'@'127.0.0.1' IDENTIFIED BY '...';
GRANT REPLICATION CLIENT ON *.* TO 'pulse_read'@'127.0.0.1';
GRANT SELECT ON shop.orders TO 'pulse_read'@'127.0.0.1';
```

How far a replica is behind:

- **PostgreSQL:** 0 when it is connected to its primary and has replayed everything it received, so a
  quiet primary never looks like a slow replica. Otherwise the age of the last change it replayed.
- **MySQL and MariaDB:** what the server reports (`SHOW REPLICA STATUS`). When replication has stopped
  there is no number, and a monitor that judges the delay alerts with that reason.
- **Redis:** 0 while the link to its primary is up, else how long it has been down.
