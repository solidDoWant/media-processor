# Configuration

## Watcher config file

The watcher reads a YAML configuration file at startup. Pass the path with `--config` (default: `config.yaml`).

### Schema

A JSON Schema for the watcher config is available [here](https://github.com/solidDoWant/media-processor/blob/master/schemas/watcher.schema.json).

Editors that support [yaml-language-server](https://github.com/redhat-developer/yaml-language-server) (VS Code with the YAML extension, Neovim via nvim-lspconfig, etc.) will pick up the schema automatically from the modeline comment shown in the example below, giving you inline validation and autocompletion.

### Full example

```yaml
# yaml-language-server: $schema=https://raw.githubusercontent.com/solidDoWant/media-processor/refs/heads/master/schemas/watcher.schema.json

# scanInterval controls how often each watch directory is scanned.
# Accepts a Go duration string (e.g. "5s", "1m30s").
# Defaults to "5s" (every 5 seconds) when omitted.
scanInterval: 5s

# failureRetry controls how a file whose workflow keeps failing is retried.
# Every field is optional; the values shown are the defaults.
failureRetry:
  maxAttempts: 5        # consecutive failed runs before the file is quarantined
  initialBackoff: 1m    # wait after the first failed run
  maxBackoff: 1h        # cap on the doubling wait

watches:
  - name: movies
    input:
      path: /downloads/movies   # directory the watcher scans
    mediaType: movie            # "movie" or "show"
    output:
      path: /processed/movies
      remotePath: /media/movies # path as seen by Radarr (omit if same as output.path)
    ignorePatterns:
      - \.!qB$                  # incomplete qBittorrent downloads
      - (^|/)_unpack(/|$)       # unpack-in-progress directories
    preserveSource: false       # delete source after processing (default)
    retainEmptyDirectories: false  # prune empty dirs after deletion (default)

  - name: shows
    input:
      path: /downloads/tv
    mediaType: show
    output:
      path: /processed/tv

  - name: archive
    input:
      path: /downloads/archive
    mediaType: movie
    output:
      path: /processed/archive
    preserveSource: true           # keep the original file
    retainEmptyDirectories: true   # leave empty directories in place
    skipCropDetection: true        # transcode the full frame, no crop detection
```

### Fields

| Field                              | Type     | Default | Description                                                                                                                                                                                                             |
| ---------------------------------- | -------- | ------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `scanInterval`                     | string   | `5s`    | Go duration string (e.g. `5s`, `1m30s`) controlling how often each watch directory is scanned. Defaults to `5s` when omitted.                                                                                           |
| `failureRetry.maxAttempts`         | int      | `5`     | Number of consecutive failed runs of an unchanged file after which the file is quarantined. See [Failed-file retries and quarantine](#failed-file-retries-and-quarantine).                                              |
| `failureRetry.initialBackoff`      | string   | `1m`    | Go duration string. Wait after the first failed run before the file is dispatched again; doubles with each further failed run.                                                                                          |
| `failureRetry.maxBackoff`          | string   | `1h`    | Go duration string. Cap on the wait between failed runs. Must be greater than or equal to `failureRetry.initialBackoff`.                                                                                                 |
| `watches[].name`                   | string   | —       | **Required.** Logical name for this watch entry; used as a label in metrics.                                                                                                                                            |
| `watches[].input.path`             | string   | —       | **Required.** Path to the directory to watch. Relative paths are resolved against the watcher's working directory.                                                                                                      |
| `watches[].mediaType`              | string   | —       | **Required.** `movie` or `show`. Determines which library service (Radarr or Sonarr) is notified.                                                                                                                       |
| `watches[].output.path`            | string   | —       | **Required.** Directory where processed files for this watch entry are written.                                                                                                                                         |
| `watches[].output.remotePath`      | string   | `""`    | Path by which the output directory is known to the arr service (Radarr or Sonarr). Set this when the worker and the arr service mount the output volume at different paths. When empty, no path translation is applied. |
| `watches[].ignorePatterns`         | []string | `[]`    | Regular expressions in [RE2 syntax](https://github.com/google/re2/wiki/Syntax). A file whose path matches any pattern is silently skipped; a directory match skips the entire subtree.                                  |
| `watches[].preserveSource`         | bool     | `false` | When `true`, the source file is kept after successful transcoding.                                                                                                                                                      |
| `watches[].retainEmptyDirectories` | bool     | `false` | When `true`, parent directories that become empty after source deletion are left in place rather than being deleted up to the watch root.                                                                               |
| `watches[].skipCropDetection`      | bool     | `false` | When `true`, crop detection is skipped for files from this watch and the full frame is transcoded without a crop filter. Useful for sources known to have no black bars, avoiding the detect-crop step entirely.        |

### Failed-file retries and quarantine

On each scan the watcher dispatches every file that has no `.NAME.done` sentinel. Before it starts a workflow for a file, it looks up the latest run of that file's workflow ID in Temporal:

- **No run, or the latest run completed:** the file is dispatched.
- **The latest run is still running:** the file is skipped until the run closes.
- **The latest run failed, timed out, was terminated or was cancelled:** the file is in backoff. It is dispatched again only after `initialBackoff` has passed since that run closed, then twice that after the next failed run, and so on up to `maxBackoff`. With the defaults the waits are 1m, 2m, 4m and 8m.
- **Quarantine:** after `maxAttempts` consecutive failed runs, or as soon as a run fails with a non-retryable error (for example a corrupt or unsupported source file), the file is quarantined and is not dispatched again. The watcher logs a warning the first time it quarantines a file and counts every skipped scan in `watcher_dispatches_skipped_total` (see [metrics](metrics.md#watcher)).

The watcher stores the attempt number and the source file's size and modification time in each run's memo (`DispatchAttempt`, `SourceSize`, `SourceModTime`). The count belongs to that version of the file: when the file's size or modification time changes, for example because it was replaced with a new download, the next scan dispatches it straight away as a first attempt. To retry a quarantined file without replacing it, update its modification time (`touch` the file). Deleting the file stops the retries. Runs started by watcher versions that did not record these memo fields count as one failed run.

The backoff and quarantine state lives in Temporal, so it survives watcher restarts and is shared between watcher replicas.

## Temporal client configuration file

Both binaries build their `temporal.Client` via the [Temporal Go SDK envconfig package](https://pkg.go.dev/go.temporal.io/sdk/contrib/envconfig), which reads a TOML config file plus a set of `TEMPORAL_*` environment variables. Environment variables override file values.

The default file path is `$XDG_CONFIG_HOME/temporalio/temporal.toml` (e.g. `~/.config/temporalio/temporal.toml`); set `TEMPORAL_CONFIG_FILE` to point at a different path. `TEMPORAL_PROFILE` selects which profile to load from the file (default `default`). The Helm chart renders this file as a ConfigMap and points `TEMPORAL_CONFIG_FILE` at the mounted path.

### File format

```toml
[profile.default]
address = "temporal-frontend:7233"
namespace = "default"
api_key = "..."                      # prefer TEMPORAL_API_KEY from a Secret

[profile.default.tls]
client_cert_path           = "/etc/temporal-tls/mycerts/tls.crt"
client_key_path            = "/etc/temporal-tls/mycerts/tls.key"
server_ca_cert_path        = "/etc/temporal-tls/myca/ca.pem"
server_name                = "temporal.example.com"
disable_host_verification  = false

[profile.default.grpc_meta]
x-tenant-id = "media-processor"
```

Every field has both a TOML key (snake_case) and a `TEMPORAL_*` env var override, listed in the next section. The TLS table also accepts `client_cert_data`, `client_key_data`, and `server_ca_cert_data` keys for inline PEM bytes when mounting files is impractical; prefer the `*_path` form whenever possible.

`TEMPORAL_TASK_QUEUE` is **not** read by envconfig — it is consumed directly by the watcher and worker binaries as the workflow task queue (and the prefix used to derive activity task queues), and has no equivalent in the file.

### File-mounted API key (`file://` prefix)

The watcher and worker accept an extension to the standard `api_key` / `TEMPORAL_API_KEY` value: a `file:///absolute/path` URI tells the binary to read the API key from the named file on every Temporal RPC, rather than treating the value as the literal key. This is useful when an external rotator (Vault Agent, external-secrets refresh, etc.) updates the file in place — the new value is picked up automatically without a process restart.

Only the canonical empty-authority form with an absolute path is accepted (`file:///etc/temporal/my-api-key`). Relative paths and the single-slash `file:/path` form are rejected at startup. The file is also read once at startup so a misconfigured path fails immediately rather than at the first RPC.

Reads happen on every unary RPC, but the cost is negligible: Kubernetes Secret-mounted files (and Vault Agent–templated files) are tmpfs-backed and atomic, so each read is a few syscalls in RAM.

## Environment variables

Variables marked **Required** cause the binary to exit immediately if unset or empty. All `TEMPORAL_*` variables (except `TEMPORAL_TASK_QUEUE`) override the equivalent field in the loaded profile of the [Temporal client configuration file](#temporal-client-configuration-file).

### Shared (watcher and worker)

| Variable                                 | Type         | Default                                     | Required     | Description                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                |
| ---------------------------------------- | ------------ | ------------------------------------------- | ------------ | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `LOG_LEVEL`                              | string       | `info`                                      | Optional     | Log verbosity: `debug`, `info`, `warn`, or `error`. Unrecognised values fall back to `info`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                               |
| `TEMPORAL_CONFIG_FILE`                   | path         | `$XDG_CONFIG_HOME/temporalio/temporal.toml` | Optional     | Path to the Temporal client configuration file. The Helm chart sets this to `/etc/temporal/temporal.toml`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                 |
| `TEMPORAL_PROFILE`                       | string       | `default`                                   | Optional     | Profile name to load from the configuration file.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                          |
| `TEMPORAL_ADDRESS`                       | `host:port`  | `localhost:7233`                            | Optional     | Temporal frontend address (e.g. `temporal-frontend:7233`). Overrides `address` in the loaded profile. When neither this nor the file sets a value, the SDK defaults to `localhost:7233`; production deployments must set one of them so the startup health check can reach the frontend.                                                                                                                                                                                                                                                                                                                   |
| `TEMPORAL_NAMESPACE`                     | string       | `default`                                   | Optional     | Temporal namespace the workflows execute in. Overrides `namespace` in the loaded profile.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                  |
| `TEMPORAL_API_KEY`                       | string       | `""`                                        | Optional     | API key for authenticated Temporal frontends (e.g. Temporal Cloud). Overrides `api_key` in the loaded profile. Sent as `Authorization: Bearer <key>` on every RPC. Accepts the `file:///absolute/path` extension — see [File-mounted API key](#file-mounted-api-key-file-prefix).                                                                                                                                                                                                                                                                                                                          |
| `TEMPORAL_TLS`                           | bool         | `false`                                     | Optional     | When `true`, enable TLS to the Temporal frontend even if the file's `[tls]` table is absent. Overrides the `disabled` field in the loaded profile's `[tls]` table.                                                                                                                                                                                                                                                                                                                                                                                                                                         |
| `TEMPORAL_TLS_CLIENT_CERT_PATH`          | path         | `""`                                        | Optional     | Path to the client certificate PEM file for mTLS. Overrides `tls.client_cert_path`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                        |
| `TEMPORAL_TLS_CLIENT_CERT_DATA`          | string (PEM) | `""`                                        | Optional     | Inline client certificate PEM. Mutually exclusive with `TEMPORAL_TLS_CLIENT_CERT_PATH`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                    |
| `TEMPORAL_TLS_CLIENT_KEY_PATH`           | path         | `""`                                        | Optional     | Path to the client private key PEM file for mTLS. Overrides `tls.client_key_path`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                         |
| `TEMPORAL_TLS_CLIENT_KEY_DATA`           | string (PEM) | `""`                                        | Optional     | Inline client private key PEM. Mutually exclusive with `TEMPORAL_TLS_CLIENT_KEY_PATH`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                     |
| `TEMPORAL_TLS_SERVER_CA_CERT_PATH`       | path         | `""`                                        | Optional     | Path to a CA certificate PEM file used to verify the server. Overrides `tls.server_ca_cert_path`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                          |
| `TEMPORAL_TLS_SERVER_CA_CERT_DATA`       | string (PEM) | `""`                                        | Optional     | Inline CA certificate PEM. Mutually exclusive with `TEMPORAL_TLS_SERVER_CA_CERT_PATH`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                     |
| `TEMPORAL_TLS_SERVER_NAME`               | string       | `""`                                        | Optional     | SNI / cert-verification hostname override. Overrides `tls.server_name`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                    |
| `TEMPORAL_TLS_DISABLE_HOST_VERIFICATION` | bool         | `false`                                     | Optional     | Skip server certificate hostname verification. Development-only.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                           |
| `TEMPORAL_GRPC_META_*`                   | string       | `""`                                        | Optional     | gRPC metadata headers added to every Temporal RPC. Suffix is the header name with `-` replaced by `_` and uppercased (e.g. `TEMPORAL_GRPC_META_X_TENANT_ID` sets `x-tenant-id`).                                                                                                                                                                                                                                                                                                                                                                                                                           |
| `TEMPORAL_CODEC_ENDPOINT`                | URL          | `""`                                        | Optional     | Remote payload codec endpoint. Overrides `codec.endpoint`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                 |
| `TEMPORAL_CODEC_AUTH`                    | string       | `""`                                        | Optional     | Authorization header value sent to the payload codec endpoint. Overrides `codec.auth`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                     |
| `TEMPORAL_TASK_QUEUE`                    | string       | `media-processor`                           | Optional     | Workflow task queue: the watcher dispatches workflows here and the worker (when its `WORKER_ACTIVITIES` set includes `workflow`) polls it. The same value is also used as the prefix for activity task queues — each activity polls `{TEMPORAL_TASK_QUEUE}-{activity-token}` (see [Activity task queues](#activity-task-queues)). Read directly by the binaries (not via envconfig).                                                                                                                                                                                                                       |
| `HEALTH_ADDR`                            | string       | `:8080` (worker) / `:8081` (watcher)        | Optional     | TCP address for the HTTP health server. Exposes `/healthz` (liveness) and `/readyz` (readiness). Always enabled; override to change the listen address.                                                                                                                                                                                                                                                                                                                                                                                                                                                    |
| `METRICS_ADDR`                           | string       | `:9090` (worker) / `:9091` (watcher)        | Optional     | TCP address for the Prometheus `/metrics` pull endpoint. Always exposed; override to change the listen address. The two binaries default to distinct ports so they can run side-by-side on the same host.                                                                                                                                                                                                                                                                                                                                                                                                  |
| `METRICS_SCRAPE_WAIT_TIMEOUT`            | duration     | `60s`                                       | Optional     | After drain (worker `Run` returns or watcher scan loop exits), the process holds the `/metrics` endpoint open until Prometheus collects one final scrape or this timeout elapses. Set this to at least 2x your Prometheus scrape interval so a missed first scrape still has time to retry before the deadline. Set to `0s` to disable the gate (the process exits immediately after drain without waiting for a scrape). On Kubernetes, this and `WORKER_STOP_TIMEOUT` must both fit within the pod's `terminationGracePeriodSeconds`; see [helm.md](helm.md#termination-and-drain) for the relationship. |

### Watcher only

| Variable                                     | Type | Default | Required | Description                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                    |
| -------------------------------------------- | ---- | ------- | -------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `WATCHER_TEMPORAL_SEARCH_ATTRIBUTES_ENABLED` | bool | `true`  | Optional | When `true`, each dispatched workflow is started with the four custom Temporal search attributes listed in [Temporal search attributes](#temporal-search-attributes). The attributes must be pre-registered in the namespace (see below) before the watcher starts; if they are not registered, dispatch fails and the watcher logs the registration command. When `false`, search attributes are skipped entirely and Memo is still attached. Disable this when running against a Temporal server without advanced visibility configured. Parsed via Go's `strconv.ParseBool`, which accepts `1`, `t`, `T`, `TRUE`, `true`, `True`, `0`, `f`, `F`, `FALSE`, `false`, `False`. |

### Worker only

| Variable                          | Type     | Default                              | Required     | Description                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                     |
| --------------------------------- | -------- | ------------------------------------ | ------------ | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `WORKER_ACTIVITIES`               | string   | `all`                                | Optional     | Comma-separated list of activity tokens this worker pod handles. See [Activity task queues](#activity-task-queues) for the full grammar (`all`, literal token, `!token`) and the set of known tokens. The worker exits at startup if the list resolves to an empty set or contains an unknown token (with or without the `!` prefix).                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                       |
| `RADARR_URL`                      | URL      | —                                    | **Required** | Radarr base URL (e.g. `http://radarr:7878`).                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                    |
| `RADARR_API_KEY`                  | string   | —                                    | **Required** | Radarr API key.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                 |
| `SONARR_URL`                      | URL      | —                                    | **Required** | Sonarr base URL (e.g. `http://sonarr:8989`).                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                    |
| `SONARR_API_KEY`                  | string   | —                                    | **Required** | Sonarr API key.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                 |
| `MEDIA_WEBHOOK_URL`               | URL      | `""`                                 | Optional     | Endpoint POSTed to when a media file fails to process. A single aggregated notification is sent per failed run, summarising every error encountered. No notification is sent when empty.                                                                                                                                                                                                                                                                                                                                                                                                                                                        |
| `MEDIA_HARDWARE_DEVICE_PATH`      | path     | `""`                                 | Optional     | Operator override for the hardware encoding device path (e.g. `/dev/dri/renderD128`). When set, the worker uses this path verbatim and skips auto-detection; the path is validated as a character device at startup. When empty, transcode-enabled workers scan `/sys/class/drm/` for an Intel i915 render node and use the lowest-numbered match; if none is found, the software encoder is used. See [hardware-acceleration.md](hardware-acceleration.md#device-selection) for details.                                                                                                                                                          |
| `MEDIA_MIN_CROP_X`                | integer  | `10`                                 | Optional     | Minimum pixels to trim horizontally before a crop is applied. `-1` disables the threshold (any detected crop is accepted).                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                      |
| `MEDIA_MIN_CROP_Y`                | integer  | `10`                                 | Optional     | Minimum pixels to trim vertically before a crop is applied. `-1` disables the threshold.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                        |
| `MEDIA_DETECT_CROP_TIMEOUT`       | duration | `30m`                                | Optional     | Maximum time allowed for crop detection before it is considered failed (e.g. `45m`, `1h`).                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                      |
| `MEDIA_TRANSCODE_TIMEOUT`         | duration | `4h`                                 | Optional     | Maximum time allowed for transcoding before it is considered failed (e.g. `2h`, `8h`).                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                          |
| `WORKER_STOP_TIMEOUT`             | duration | _(tracks `MEDIA_TRANSCODE_TIMEOUT`)_ | Optional     | On SIGTERM, the worker stops accepting new Temporal tasks and waits up to this long for in-flight activities to finish before cancelling them. When unset, defaults to the effective `MEDIA_TRANSCODE_TIMEOUT` (which itself defaults to `4h`), so an operator who raises the transcode timeout does not also have to raise this value to keep the drain ceiling above the longest expected activity. On Kubernetes, this and `METRICS_SCRAPE_WAIT_TIMEOUT` must both fit within the pod's `terminationGracePeriodSeconds`; see [helm.md](helm.md#termination-and-drain). The Helm chart sets a chart-level default of `30s` for this variable. |
| `WORKER_IDLE_EXIT_AFTER`          | duration | _unset_                              | Optional     | When set to a positive Go duration (e.g. `5m`, `15m`), the worker initiates the same drain path as SIGTERM after this much wall-clock time elapses with zero activity- or workflow-task starts and zero in-flight tasks. Intended for KEDA `ScaledJob` rollouts so spawned Job pods terminate themselves between bursts without aborting an in-flight transcode. When unset or empty, the worker runs forever and exits only on SIGTERM/SIGINT (today's behavior). When enabled, the `media_worker_idle_exit_seconds_remaining` Prometheus gauge exposes the current countdown; the gauge is absent when the feature is disabled. The Helm chart sets this automatically for `type: scaledjob` workers; see [autoscaling.md](autoscaling.md#idle-exit) for the operator runbook (chart defaults, override path, and trade-offs). |
| `MEDIA_PROGRESS_LOG_INTERVAL`     | duration | `30s`                                | Optional     | How often a progress log line is emitted during transcoding (e.g. `1m`, `5m`). Each line includes the estimated completion percentage, elapsed time, frames processed, and `fps` (computed over the last logging interval). The same interval also drives the transcode activity's Temporal `HeartbeatTimeout`, set to `2x` this value: each FFmpeg progress tick records a heartbeat, so a stuck encode is detected and failed within roughly twice the configured interval rather than waiting for `MEDIA_TRANSCODE_TIMEOUT` to elapse. Set to `0s` to disable progress logging; this also disables heartbeat-based stall detection.          |
| `MEDIA_H265_CRF`                  | integer  | _unset_                              | Optional     | Constant-quality value for H.265 encoding. Valid values are `1`–`51` (lower is higher quality); any other value (including `0`) causes the worker to exit at startup. When unset, the encoder's built-in default is used. See [hardware-acceleration.md](hardware-acceleration.md#quality-tuning) for how this value is applied per encoder.                                                                                                                                                                                                                                                                                                    |
| `MEDIA_NOTIFY_INITIAL_INTERVAL`   | duration | `5s`                                 | Optional     | First retry interval for the Notify activity (Temporal `RetryPolicy.InitialInterval`). Must be a positive Go duration. See [Notify retry policy](#notify-retry-policy) for tuning guidance.                                                                                                                                                                                                                                                                                                                                                                                                                                                     |
| `MEDIA_NOTIFY_BACKOFF_COEFFICIENT`| float    | `1.5`                                | Optional     | Growth factor applied between successive Notify retries (Temporal `RetryPolicy.BackoffCoefficient`). Must be `>= 1.0`; `1.0` means constant spacing, larger values mean exponential growth capped by `MEDIA_NOTIFY_MAXIMUM_INTERVAL`. See [Notify retry policy](#notify-retry-policy).                                                                                                                                                                                                                                                                                                                                                           |
| `MEDIA_NOTIFY_MAXIMUM_INTERVAL`   | duration | `60s`                                | Optional     | Cap on the spacing between Notify retries (Temporal `RetryPolicy.MaximumInterval`). Must be a positive Go duration. See [Notify retry policy](#notify-retry-policy).                                                                                                                                                                                                                                                                                                                                                                                                                                                                            |
| `MEDIA_NOTIFY_MAXIMUM_ATTEMPTS`   | integer  | `15`                                 | Optional     | Total Notify attempts before the activity gives up (Temporal `RetryPolicy.MaximumAttempts`). Must be a positive integer. See [Notify retry policy](#notify-retry-policy).                                                                                                                                                                                                                                                                                                                                                                                                                                                                       |
| `MEDIA_SYNC_ANALYSIS_ENABLED`     | bool     | `true`                               | Optional     | Enables subtitle alignment and the audio-vs-audio comparison before each transcode. The output duration check runs regardless. See [Stream timing checks](#stream-timing-checks). |
| `MEDIA_OUTPUT_DURATION_TOLERANCE` | duration | `1s`                                 | Optional     | Absolute bound on how far an output stream's duration may differ from its source stream's before the transcode fails. Must be a positive duration. See [Stream timing checks](#stream-timing-checks). |
| `MEDIA_OUTPUT_DURATION_TOLERANCE_RATIO` | float | `0.005`                          | Optional     | The same bound relative to the source stream's duration, in `(0, 1]`. The larger of the two bounds applies. |
| `MEDIA_SUBTITLE_SYNC_MAX_OFFSET`  | duration | `60s`                                | Optional     | Largest subtitle offset searched for, and so the largest that can be corrected. Must be a positive duration. |
| `MEDIA_SUBTITLE_SYNC_ALIGNED_TOLERANCE` | duration | `500ms`                        | Optional     | Largest best-fit subtitle offset still treated as aligned. Streams within it are left untouched. Must be a positive duration. |
| `MEDIA_SUBTITLE_SYNC_MIN_CONFIDENCE` | float | `8`                                  | Optional     | Lowest fit confidence at which a misaligned subtitle stream is corrected: how many standard deviations the best cue/speech overlap stands above the overlap at other offsets. Streams below it are kept unchanged (or dropped only when their as-authored timing is no better than an unrelated stream's). Must be a positive number. |
| `MEDIA_SUBTITLE_SYNC_MIN_CUES`    | int      | `50`                                 | Optional     | Fewest cues a subtitle stream needs to be judged. Streams with fewer are kept unchanged. Must be a positive integer. |
| `MEDIA_SUBTITLE_SYNC_MIN_COVERAGE` | float   | `0.05`                               | Optional     | Smallest fraction of the runtime a subtitle stream's cues must cover to be judged. Streams covering less are kept unchanged. Must be between 0 and 1. |
| `MEDIA_AUDIO_SYNC_TOLERANCE`      | duration | `100ms`                              | Optional     | Largest offset between two audio streams of the same programme still treated as in sync. Must be a positive duration. |
| `METRICS_HIGH_CARDINALITY_LABELS` | bool     | `false`                              | Optional     | When true, per-item labels (title, year, episode, etc.) are attached to media workflow histogram observations. This adds fine-grained drill-down at the cost of creating a separate metric series per item, which can be expensive in your metrics backend. See [metrics.md](metrics.md#high-cardinality-labels) for the label set. Parsed via Go's `strconv.ParseBool`, which accepts `1`, `t`, `T`, `TRUE`, `true`, `True`, `0`, `f`, `F`, `FALSE`, `false`, `False`. Any other value (e.g. `yes`, `garbage`) causes the worker to exit at startup with a parse error.                                                                        |

### Transcode pre-ffmpeg liveness and arr timeouts

The transcode activity starts heartbeating as soon as it begins (when `MEDIA_PROGRESS_LOG_INTERVAL` is non-zero), before it touches the filesystem or the Sonarr/Radarr API. A slow stat, directory creation, existing-output check, or artwork lookup on busy storage therefore no longer trips the activity's `HeartbeatTimeout`. Enable debug logging to see which pre-ffmpeg step is running (`transcode: stat source file`, `create output dir`, `check for reusable existing output`, `fetch artwork`).

The cover-art lookup is optional and is bounded to 15 seconds. A timeout is handled like any other artwork failure: a warning is logged, the transcode proceeds without cover art, and `media_workflow_artwork_fetch_skipped_total` is incremented. Every HTTP request the worker makes to Sonarr and Radarr also has a fixed 30 second timeout, so a hung arr instance cannot block an activity indefinitely. Neither timeout is configurable.

### Notify retry policy

The Notify activity issues the Sonarr/Radarr scan command after a successful transcode and blocks until the import command reaches a terminal state. It is the last activity in the workflow before Cleanup, and a `Result="unsuccessful"` from the arr command (the file was not picked up by the scan) returns a retryable error. The four `MEDIA_NOTIFY_*` variables are the four fields of the Temporal `RetryPolicy` applied to this activity.

Two outcomes are **not** retried, because the import can never succeed. In both, the workflow logs the event, increments a counter, removes the transcoded output file (which a successful import would normally have consumed), and finishes successfully without firing the failure webhook:

- **Not in the library** (`media_workflow_import_skipped_not_in_library_total`): the arr has no queue entry for the download, and it parses the release name but matches no movie or series. The movie or series was deleted, or is no longer monitored.
- **Not an upgrade** (`media_workflow_import_skipped_not_upgrade_total`): the arr rejected the file because the library already has an equal or better one. If the arr still has a queue entry for the download, the worker also removes that entry, so it doesn't stay stuck reporting "No files found are eligible for import" after the output is deleted. The download client keeps its copy (torrents keep seeding) and the release is not blocklisted. Downloads covering several episodes (season packs) are left in the queue, because removing the entry removes every episode.

How the worker works out which download a file belongs to: it looks for the arr queue entry whose output folder contains the file. This works when the file has an obfuscated name (for example `xumq7TyZCqJpYDTTnZkk.mkv`) or a release name the arr parses wrongly. The entry's download ID is sent with the scan, so the arr imports the file as part of that download without parsing its name. Only when no queue entry matches does the worker parse the file name, then the folder name.

A file whose name and folder name can't be parsed at all is **not** treated as "not in the library". The scan is retried and, if it keeps failing, the workflow fails and fires the failure webhook. The output is left in place for a manual import.

The default schedule (5s, 7.5s, 11s, 17s, 25s, 38s, 57s, then 60s × 7 across 15 attempts ≈ 9–10 minutes total wall time) is tuned for the most common failure mode: NFS attribute-cache staleness on the arr side. When the arr service mounts the media volume over NFS, the kernel client caches directory entries for up to `acdirmax` seconds (default `60s`); a scan issued immediately after the file is written may see the stale cache and report no successful import. The early retries (5–17s) cover transient arr command-pool saturation; the tail (capped at 60s) extends past a typical NFS cache window so at least one attempt sees the refreshed dirent.

Tuning notes:

- Faster retries below `acdirmax` do not help the NFS-cache failure mode; they only help arr-side transient errors. Lowering `MEDIA_NOTIFY_INITIAL_INTERVAL` further mostly burns budget.
- The activity's `StartToCloseTimeout` is `1h` per attempt. The total wall-clock ceiling is `MEDIA_NOTIFY_MAXIMUM_ATTEMPTS × 1h` (per-attempt timeout) plus the sum of inter-attempt intervals, but in practice each attempt finishes in seconds and the inter-attempt intervals dominate.
- `MEDIA_NOTIFY_BACKOFF_COEFFICIENT=1.0` produces constant spacing equal to `MEDIA_NOTIFY_INITIAL_INTERVAL`; useful when you want predictable polling.
- Each Notify attempt re-issues the scan command, which the arr service queues in its 3-thread executor. Aggressive retries against a busy arr instance can amplify the queue; if you run many parallel imports, prefer growing the backoff coefficient over raising the attempt count.

### Stream timing checks

The transcode activity checks stream timing before and after it writes the output. Everything below is logged with the stream index, the measured values and the thresholds in force, so the thresholds can be tuned against real files. Results are also reported as [metrics](metrics.md#worker--stream-timing-checks).

Before the transcode, the worker reads the source once. It decodes only the main audio stream, to 16 kHz mono, and short windows of the other audio streams. Video is never decoded. The main audio stream is the first retained English stream that is not a commentary track.

- **Duration against the video.** A retained audio stream whose duration differs from the video's by more than 2% (at least 2 s) is logged as a warning, and the file is flagged for review. Subtitle streams are sparse, so their duration is the end of their last cue, and only a stream that ends well after the video is reported. Ending early is normal. The file is still processed.
- **Subtitle alignment** (when `MEDIA_SYNC_ANALYSIS_ENABLED` is true). Speech is detected in the main audio stream. If less than 2% or more than 80% of the main audio is classified as speech (for example a score-heavy or effects-heavy mix where the detector cannot separate dialogue), detection is treated as unusable: every subtitle stream is kept unchanged (outcome `inconclusive`), the decision is logged and `media_workflow_subtitle_sync_speech_unusable_files_total` is incremented. Otherwise each retained subtitle stream is first screened, and kept unchanged without being judged (outcome `skipped`) when it carries the forced disposition flag or has "forced" in its title, has fewer than `MEDIA_SUBTITLE_SYNC_MIN_CUES` cues, or its cues cover less than `MEDIA_SUBTITLE_SYNC_MIN_COVERAGE` of the runtime. The remaining streams' cue intervals (text or PGS) are compared with the speech to find the constant offset (within `MEDIA_SUBTITLE_SYNC_MAX_OFFSET`) and the frame-rate scale (none, 25/23.976, 23.976/25, 24/23.976 or 23.976/24) at which cues overlap speech best. The fit also reports the as-authored score (the overlap at offset 0 with no scale) and the background score (the median overlap at offsets well away from the as-authored timing, which is what an unrelated stream would score). Keeping the stream is the default, and the outcome is decided in this order:
  - `aligned`: the best fit has no scale and an offset within `MEDIA_SUBTITLE_SYNC_ALIGNED_TOLERANCE`, or the as-authored score is within 2% of the best fit's score, whatever the confidence. Either way, the as-authored score must also be at least two robust standard deviations above the background score, so an unrelated stream whose every fit sits at background level is not mistaken for an aligned one. The stream is copied untouched, bit for bit.
  - `corrected`: the fit confidence is at least `MEDIA_SUBTITLE_SYNC_MIN_CONFIDENCE` and the best fit scores at least 5% better than the as-authored timing. The stream's packet timestamps are shifted and scaled onto the speech. Only timestamps change, so this works for text and image subtitles. Cues that would move before the start of the file are dropped. When a stream is moved earlier, its re-timed cues can sit up to the offset further into the file than their timestamps. Matroska allows this, but a player that has just seeked may show them late.
  - `dropped`: the as-authored score is no better than the background (within one robust standard deviation of it), so the stream as authored matches the dialogue no better than an unrelated stream would. If it was the default subtitle stream, an English stream found aligned (or, failing that, corrected) becomes the default.
  - `uncertain`: anything else. The as-authored timing beats the background but the fit is not confident enough to correct, so the stream is kept unchanged and a warning is logged with every score and threshold.
- **Audio against audio** (when `MEDIA_SYNC_ANALYSIS_ENABLED` is true). Retained audio streams in the main stream's language that are not commentary tracks are compared with the main stream by cross-correlating loudness envelopes in three 60 s windows (the whole file when it is under 3 minutes). A stream that is offset by more than `MEDIA_AUDIO_SYNC_TOLERANCE`, or drifts between windows, while a majority of the other streams agree with each other, is dropped. With no majority (for example two streams that disagree), a stream whose duration is off from the video's is dropped if a stream without that problem remains. Otherwise every stream is kept, the disagreeing streams are logged, and the file is flagged. Audio is never re-timed. If the main stream itself is dropped, subtitle streams are left untouched, because their alignment was measured against it.

After the transcode, the output is read again and every stream is compared with the source stream it came from: audio and video durations must match, and a subtitle stream's last cue must end where the source's did after any correction. A difference larger than `MEDIA_OUTPUT_DURATION_TOLERANCE` or `MEDIA_OUTPUT_DURATION_TOLERANCE_RATIO` × the source duration (whichever is larger) means the transcode itself changed the stream's timing. The activity then fails with a non-retryable `OutputStreamDurationMismatch` error, and the output is deleted instead of being moved into place.

Both scans read the whole file without decoding video, so they add one sequential read of the source and one of the output to each transcode. They are skipped when an existing output is reused.

### Corrupt source packets

A source can hold a few damaged packets even when its container is valid and the download verified, for example when the release was posted with the damage. Like the `ffmpeg` command-line tool, the transcode skips a packet that a decoder rejects as invalid data instead of failing. The skipped packet shows up as a brief glitch in the output. This applies to every stream the transcode decodes: the video stream when it is re-encoded, and the audio stream the downmix is made from. Streams that are copied are passed through unchanged. Any other decoder error still fails the transcode.

The first skipped packet on each stream is logged as a warning with the stream index and the packet's position in seconds. Later ones are only counted, and a warning with the count per stream is logged when the transcode ends. The total is reported as `corrupt_packets_skipped` in the Transcode activity result and as the `media_workflow_transcode_corrupt_packets_skipped_total` [metric](metrics.md#worker--media-workflow), so damaged outputs can be found later.

A badly damaged source still fails. The transcode stops once a stream has skipped more than 50 packets and more than 1% of the packets sent to its decoder so far. The check runs after every skipped packet and again at the end. The activity then fails with a non-retryable `MediaInputError` whose message names the stream and the counts, the failure webhook fires, and no output is written. The limits are not configurable.

### Transcode admission controller

Transcode-enabled workers gate activity admission on observed worker load (Intel i915 GPU utilization or container CPU usage; see [hardware-acceleration.md](hardware-acceleration.md#load-probe-permissions)). The supplier admits work while the worker is underutilized and blocks new reservations once the smoothed load reaches the configured threshold. When the load probe cannot initialize or fails mid-stream, the supplier falls back to a static cap and emits `media_worker_transcode_admission_mode{mode="static"}=1`; see [hardware-acceleration.md](hardware-acceleration.md#static-cap-fallback) for the fallback rules and [metrics.md](metrics.md#worker--transcode-admission-controller) for the per-pod metrics.

| Variable                                          | Type     | Default | Description                                                                                                                                                                                                                                          |
| ------------------------------------------------- | -------- | ------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `MEDIA_TRANSCODE_LIMITER_STATIC_CAP`              | integer  | `5`     | Hard ceiling on the number of in-flight transcodes admitted by this worker. Acts as a defensive backstop in probe mode and as the sole admission gate in static-cap-only fallback mode. Must be a positive integer.                                  |
| `MEDIA_TRANSCODE_LIMITER_GPU_THRESHOLD`           | float    | `0.8`   | Smoothed load value at or above which the supplier blocks new reservations in probe mode. Range: `(0, 1]`. The probe value is the EWMA-smoothed reading from the configured probe (i915 GPU video-engine busy or cgroup v2 CPU usage).                |
| `MEDIA_TRANSCODE_LIMITER_POST_ADMISSION_COOLDOWN` | duration | `3s`    | Minimum interval between two successive admissions. Spaces out activity dispatch so the probe can react to a newly admitted transcode before the next one is admitted.                                                                                |
| `MEDIA_TRANSCODE_LIMITER_SAMPLE_INTERVAL`         | duration | `500ms` | How often the load probe is sampled. Shorter values increase responsiveness at the cost of higher overhead.                                                                                                                                            |
| `MEDIA_TRANSCODE_LIMITER_SMOOTHING_WINDOW`        | integer  | `5`     | Number of samples used to derive the EWMA smoothing factor (`alpha = 2 / (window + 1)`). Larger values dampen transient spikes; smaller values track changes more aggressively. Must be a positive integer.                                            |

These variables are only consulted on workers whose `WORKER_ACTIVITIES` set includes `transcode`. Other workers ignore them; their Temporal activity workers run with the SDK's default fixed-size slot supplier and do not emit `media_worker_transcode_*` metrics. Each non-default value is logged at startup so operators can confirm what took effect.

## Autoscaling (KEDA ScaledJob)

The Helm chart can render selected worker controllers as KEDA `ScaledJob` resources that scale 0..N based on Temporal task-queue backlog. Operator-facing surfaces:

- **`resources.controllers.<name>.type: scaledjob`** — opt a worker controller into ScaledJob rendering.
- **`resources.controllers.<name>.keda.*`** — KEDA-level fields lifted onto the `ScaledJob` spec (`maxReplicaCount`, `pollingInterval`, `successfulJobsHistoryLimit`, `failedJobsHistoryLimit`, `scalingStrategy`, `targetQueueSize`, `activationTargetQueueSize`).
- **`WORKER_IDLE_EXIT_AFTER`** (above) — the binary's idle-drain timer. The chart sets it automatically for `type: scaledjob` workers (`5m` for activity-only workers, `15m` for workers whose activities resolve to include `workflow`); when unset or empty, the worker runs forever (today's behaviour for non-scaledjob workers).
- **Per-controller `PodDisruptionBudget` defaults** — every `type: scaledjob` controller gets `maxUnavailable: 0` by default (vs. `enabled when replicas > 1, minAvailable: 1` for `type: deployment`). Opt out per-controller via `podDisruptionBudget: null` or `podDisruptionBudget.enabled: false`.

**Cluster prerequisites** for `type: scaledjob`: KEDA &gt;= 2.16 and Temporal server &gt;= 1.24 (for the `ApproximateBacklogCount` field the KEDA Temporal scaler reads) must be installed cluster-side. The chart only renders the `ScaledJob` and `TriggerAuthentication` resources; the operator and CRDs are not bundled.

For the operator runbook (chart values reference, the worked split-deployment example, and the trade-offs cold-start latency / sticky-cache loss / undrainable-node window), see [autoscaling.md](autoscaling.md). For the chart values reference in the context of the rest of the chart, see [helm.md](helm.md#autoscaling-keda-scaledjob).

## Activity task queues

Each Temporal activity in the media workflow polls a dedicated task queue, named by appending the activity token to `TEMPORAL_TASK_QUEUE` (default `media-processor`). The workflow itself runs on the prefix-only queue.

| Token            | Task queue                       | Method invoked          |
| ---------------- | -------------------------------- | ----------------------- |
| `workflow`       | `media-processor`                | `MediaWorkflow`         |
| `probe`          | `media-processor-probe`          | `Probe`                 |
| `detect-crop`    | `media-processor-detect-crop`    | `DetectCrop`            |
| `transcode`      | `media-processor-transcode`      | `Transcode`             |
| `notify`         | `media-processor-notify`         | `Notify`                |
| `cleanup`        | `media-processor-cleanup`        | `Cleanup`               |
| `notify-failure` | `media-processor-notify-failure` | `NotifyFailure`         |

`WORKER_ACTIVITIES` selects which of these tokens a worker pod handles. The value is a comma-separated list evaluated left-to-right against an initially empty set:

- `all` — sets the working set to every known token.
- `name` — adds that token to the set.
- `!name` — removes that token from the set.

The worker exits at startup if the resolved set is empty, or if any token (with or without `!`) is unknown.

Common configurations:

| Use case                              | `WORKER_ACTIVITIES`              |
| ------------------------------------- | -------------------------------- |
| Default all-in-one (workflow + every activity) | `all` (or unset)        |
| General worker, no transcode          | `all,!transcode`                 |
| Transcode-only autoscaling pool       | `transcode`                      |
| Workflow + transcode                  | `workflow,transcode`             |
| Probe and detect-crop only            | `probe,detect-crop`              |

Whitespace around tokens and empty entries are tolerated. The `workflow` token is opt-in: a pod that does not include it will not run the workflow function, leaving workflow execution to other pods. This is useful for autoscaling groups dedicated to a high-overhead activity (e.g. transcode) where you want admission control to apply only to that activity.

For each token in the resolved set, the worker starts one Temporal `Worker` polling the matching queue. The workflow registers itself on the prefix-only queue; each activity registers itself on its activity-specific queue. Workflow `ExecuteActivity` calls set `ActivityOptions.TaskQueue` so each activity routes to the correct pod regardless of which pod is executing the workflow body.

## Path translation

After transcoding, the worker notifies Radarr or Sonarr by sending the path of the output file. If the worker and the arr service mount the output volume at different paths, set `watches[].output.remotePath` in the watcher config to the path the arr service uses for that volume. The worker will substitute `output.remotePath` for `output.path` in the notification path before sending the import command.

Example: the worker writes to `/processed/radarr` but Radarr sees the same volume as `/media/radarr`:

```yaml
watches:
  - name: movies
    input:
      path: /downloads/movies
    mediaType: movie
    output:
      path: /processed/radarr
      remotePath: /media/radarr
```

An output file at `/processed/radarr/sub/Movie.mkv` is sent to Radarr as `/media/radarr/sub/Movie.mkv`.

When the worker and the arr service already see the output volume at the same path, omit `output.remotePath` — the local output path is used as-is.

## Temporal search attributes

When `WATCHER_TEMPORAL_SEARCH_ATTRIBUTES_ENABLED` is `true` (the default), the watcher attaches four custom search attributes to every dispatched media workflow. These make workflows filterable in the Temporal Web UI and queryable via the visibility API using expressions like `MediaMappingName = "movies"` or `MediaFilePathSegments = "Season 01"`.

Every dispatched workflow also receives a **Memo** with the full absolute `MediaFilePath`, the watch root, and other context. Memo is always attached regardless of the search-attribute setting, and its fields are visible in the Temporal Web UI's per-run detail pane without any namespace-level registration.

### Attribute names and types

| Attribute name          | Type          | Value                                                                       |
| ----------------------- | ------------- | --------------------------------------------------------------------------- |
| `MediaFilePathSegments` | `KeywordList` | Path components of the input file relative to the watch root, split on `/` |
| `MediaTitle`            | `Text`        | Basename of the input file (full-text searchable)                           |
| `MediaType`             | `Keyword`     | `movie` or `show`                                                           |
| `MediaMappingName`      | `Keyword`     | Name of the watch mapping that matched the file                             |

Notes:

- `MediaFilePathSegments` is a `KeywordList` rather than a single `Keyword` because the Postgres advanced-visibility schema stores Keyword search attributes as `VARCHAR(255)`, and absolute media file paths frequently exceed that. Splitting on the path separator keeps each indexed value short and lets you query for any directory or filename in the path with equality (e.g. `MediaFilePathSegments = "Season 01"` finds every workflow whose path contains a `Season 01` segment). Each individual segment is defensively truncated to 255 runes for backend portability.
- Segments are computed *relative to the watch root* — the absolute prefix is shared by every workflow from a given watch and adds no distinguishing information. To filter by watch, use `MediaMappingName`.
- The full absolute path is always attached as `MediaFilePath` in the workflow Memo, alongside the watch root, so the Temporal Web UI's per-run detail pane shows the original path even when `WATCHER_TEMPORAL_SEARCH_ATTRIBUTES_ENABLED=false`.
- Both `MediaFilePathSegments` and `MediaTitle` reflect the original input path. When `output.remotePath` is set in the watcher config, the rewritten path is **not** used here.

### One-time registration

Custom search attributes are namespace-scoped and must be registered once before the watcher starts with `WATCHER_TEMPORAL_SEARCH_ATTRIBUTES_ENABLED=true`. Registration requires advanced visibility (an Elasticsearch-backed self-hosted Temporal server, Postgres advanced visibility, or Temporal Cloud). Run:

```sh
temporal operator search-attribute create \
  --namespace <namespace> \
  --name MediaFilePathSegments --type KeywordList \
  --name MediaTitle --type Text \
  --name MediaType --type Keyword \
  --name MediaMappingName --type Keyword
```

Replace `<namespace>` with the Temporal namespace the watcher connects to (the value of `TEMPORAL_NAMESPACE`, default `default`).

If the attributes are not registered and the watcher starts with `WATCHER_TEMPORAL_SEARCH_ATTRIBUTES_ENABLED=true`, every workflow dispatch will fail. The watcher logs a clear error message including the full registration command and the attribute names. Set `WATCHER_TEMPORAL_SEARCH_ATTRIBUTES_ENABLED=false` to skip search attributes (e.g. when running against a basic-visibility Temporal server).

### Migrating from `MediaFilePath` and `MediaWatchRoot`

Earlier versions of the watcher registered `MediaFilePath` as a `Keyword`. On Postgres advanced visibility this caused `pq: value too long for type character varying(255)` errors in the visibility queue processor for any path longer than 255 characters, leaving the affected workflows missing from the Temporal Web UI. The new `MediaFilePathSegments` `KeywordList` avoids the cap by storing the relative path components individually as a JSONB array.

`MediaWatchRoot` was also dropped from the search attribute set: it duplicated information already available via `MediaMappingName` (the operator-chosen label that uniquely identifies a watch) and was itself a `Keyword` subject to the same 255-character limit. Both fields remain in the workflow Memo for human-readable debugging.

To migrate:

1. Register the new `MediaFilePathSegments` attribute on the namespace using the command above.
2. Deploy the new watcher.
3. Update any visibility queries: replace `MediaFilePath` with `MediaFilePathSegments`; replace `MediaWatchRoot = "..."` with `MediaMappingName = "..."` using the corresponding watch's configured name.
4. (Optional) Remove the now-unused old attributes: `temporal operator search-attribute remove --namespace <namespace> --name MediaFilePath --name MediaWatchRoot`.
