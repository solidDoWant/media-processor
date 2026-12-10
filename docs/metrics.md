# Metrics and observability

## Prometheus endpoint

The watcher and worker each serve metrics in Prometheus text format on `/metrics`. Defaults are picked so the two binaries can run side-by-side on the same host without colliding:

| Binary  | Default metrics address | Override env var |
| ------- | ----------------------- | ---------------- |
| Worker  | `:9090`                 | `METRICS_ADDR`   |
| Watcher | `:9091`                 | `METRICS_ADDR`   |

Scrape config example:

```yaml
scrape_configs:
  - job_name: media-processor
    static_configs:
      - targets: ["worker:9090", "watcher:9091"]
```

A ready-to-import Grafana dashboard covering the metrics below lives at [`deploy/grafana/media-processor-dashboard.json`](../deploy/grafana/media-processor-dashboard.json) (see [`deploy/grafana/README.md`](../deploy/grafana/README.md) for import steps).

### Scrape on shutdown

When a worker pod shuts down, the binary holds the `/metrics` endpoint open after activity drain to give Prometheus one final scrape covering end-of-lifecycle samples. The wait is bounded by `METRICS_SCRAPE_WAIT_TIMEOUT` (Go duration string, default `60s`); set it to `0s` to disable the gate. The endpoint then closes and the process exits.

For Kubernetes, ensure `terminationGracePeriodSeconds` on the worker pod is at least `METRICS_SCRAPE_WAIT_TIMEOUT` plus the longest activity drain you tolerate, otherwise the pod will be killed before the gate can wait for the scrape.

## Metric reference

### Worker — media workflow

| Metric                                               | Type      | Unit    | Description                                                                                                                                                                                                                                                                                                                 |
| ---------------------------------------------------- | --------- | ------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `media_workflow_source_duration_seconds`             | histogram | seconds | Distribution of source media file durations as reported by probe (workload characterization).                                                                                                                                                                                                                               |
| `media_workflow_source_file_size_bytes`              | histogram | bytes   | Distribution of source file sizes before transcoding.                                                                                                                                                                                                                                                                       |
| `media_workflow_destination_file_size_bytes`         | histogram | bytes   | Distribution of output file sizes after transcoding. Compare against source for compression ratio.                                                                                                                                                                                                                          |
| `media_workflow_transcode_duration_seconds`          | histogram | seconds | Wall-clock time spent transcoding. Carries codec / hardware-acceleration / crop tags so runtime can be correlated with input characteristics. Not emitted when an existing output at the destination path is reused without re-encoding (the source/destination size histograms still fire so corpus shape stays accurate). |
| `media_workflow_audio_track_count`                   | gauge     | tracks  | Audio track count from the most recent probe per label combination.                                                                                                                                                                                                                                                         |
| `media_workflow_subtitle_track_count`                | gauge     | tracks  | Subtitle track count from the most recent probe per label combination.                                                                                                                                                                                                                                                      |
| `media_workflow_commentary_tracks_removed` | gauge | tracks | Commentary audio and subtitle streams (disposition flag or a title containing "commentary") that the transcode step removes, from the most recent probe per label combination. A sole audio track marked as commentary is kept to avoid a silent file and is not counted. |
| `media_workflow_invalid_files_total`                 | counter   | —       | Files skipped because they could not be probed or contained no video stream.                                                                                                                                                                                                                                                |
| `media_workflow_artwork_fetch_skipped_total`         | counter   | —       | Transcode runs where artwork fetch was attempted but yielded no embeddable image.                                                                                                                                                                                                                                           |
| `media_workflow_import_skipped_not_in_library_total` | counter   | —       | Files whose Radarr/Sonarr import was skipped because the media item is no longer in the library (the movie/series was removed or is no longer monitored). The transcode still completed; the workflow removes the orphaned output and finishes successfully without firing the failure webhook.                             |
| `media_workflow_import_skipped_not_upgrade_total`    | counter   | —       | Files whose Radarr/Sonarr import was skipped because the library already holds an equal or better file, so the release was rejected as "not an upgrade" (quality or custom-format). The transcode still completed; the workflow removes the orphaned output and finishes successfully without firing the failure webhook.   |
| `media_workflow_transcode_corrupt_packets_skipped_total` | counter | packets | Source packets a decoder rejected as corrupt and the transcode skipped (see [configuration.md](configuration.md#corrupt-source-packets)). Each one is a brief glitch in the output. Not emitted for a transcode that failed because a stream had too many corrupt packets. |
| `media_workflow_metrics_errors_total`                | counter   | —       | Radarr/Sonarr `GetInfo` lookups that did not return a result while resolving high-cardinality tags — either a backend error (unreachable, auth failure, etc.) or the library could not parse the filename to a known item.                                                                                                  |

End-to-end workflow latency, schedule-to-start latency, retry counts, and worker poll metrics are emitted by the Temporal SDK — see the [Temporal SDK metrics section](#worker--temporal-sdk) below. Per-activity execution latency is also available there, but only with SDK tags; the application-side `media_workflow_transcode_duration_seconds` above carries the media-domain tags needed to slice runtime by codec, hardware acceleration, and crop.

### Worker — stream timing checks

Emitted by the transcode activity for the checks described in [configuration.md](configuration.md#stream-timing-checks). Every series carries the base `media_type` and `mapping_name` labels. Not emitted when an existing output is reused.

| Metric                                                | Type      | Unit    | Labels                    | Description                                                                                                                                                                                                                  |
| ----------------------------------------------------- | --------- | ------- | ------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `media_workflow_sync_streams_checked_total`           | counter   | —       | `stream_type`, `outcome`  | Streams that went through a timing check. `stream_type` is `subtitle` or `audio`. `outcome` is `aligned`, `corrected` (subtitles only), `dropped`, `flagged` (audio only), `uncertain` (subtitles only: kept unchanged because the fit was not confident enough to correct), `skipped` (subtitles only: forced or too sparse to judge, kept unchanged) or `inconclusive` (kept unchanged because the check could not run).                                 |
| `media_workflow_subtitle_sync_correction_seconds`     | histogram | seconds | `scale`                   | Absolute offset applied to each corrected subtitle stream. `scale` is the frame-rate factor applied with it (`1.0000` when only an offset was needed, `0.9590` for 25 → 23.976, and so on).                                  |
| `media_workflow_sync_flagged_files_total`             | counter   | —       | `reason`                  | Files flagged for manual review. `reason` is `audio_desync` (audio streams of the same programme disagree and none could be singled out to drop) or `source_duration_mismatch` (a source audio or subtitle stream's duration is far from the video's). The file is still processed. |
| `media_workflow_subtitle_sync_speech_unusable_files_total` | counter | — | — | Files whose main audio was classified as speech for less than 2% or more than 80% of its length. Speech detection is treated as unusable and every subtitle stream is kept unchanged. |
| `media_workflow_output_duration_mismatch_total`       | counter   | —       | —                         | Transcodes failed because an output stream's duration did not match its source stream's. The output is not published. Any increase points at a media-processor bug.                                                         |

A rising `outcome="dropped"`, `outcome="corrected"` or `outcome="uncertain"` rate, a rising `media_workflow_subtitle_sync_speech_unusable_files_total` across a batch, or any `media_workflow_output_duration_mismatch_total`, is worth investigating. The matching worker log lines start with `stream sync:`.

### Worker — transcode admission controller

These metrics describe the GPU-aware Temporal slot supplier that gates transcode-activity admission. They are **only emitted on workers whose `WORKER_ACTIVITIES` set includes `transcode`**; pods that don't run the transcode activity register no `media_worker_transcode_*` series. See [configuration.md](configuration.md#transcode-admission-controller) for the operator-tunable inputs and [hardware-acceleration.md](hardware-acceleration.md#static-cap-fallback) for the fallback rules.

| Metric                                               | Type    | Unit    | Labels | Description                                                                                                                                                                                      |
| ---------------------------------------------------- | ------- | ------- | ------ | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| `media_worker_transcode_slots_in_flight`             | gauge   | slots   | —      | Number of transcodes currently holding a slot on this worker.                                                                                                                                    |
| `media_worker_transcode_slots_blocked_seconds_total` | counter | seconds | —      | Cumulative seconds reservations spent blocked on the admission controller before being admitted or cancelled.                                                                                    |
| `media_worker_transcode_load_utilization`            | gauge   | ratio   | —      | EWMA-smoothed load probe reading, in `[0, 1]`. Source depends on the probe in use: i915 GPU video-engine busy ratio on hardware-accelerated workers, container CPU utilization in software mode. |
| `media_worker_transcode_admission_mode`              | gauge   | —       | `mode` | Active admission mode. `mode="probe"` is `1` when the load probe drives admission; `mode="static"` is `1` when the supplier has fallen back to static-cap-only mode. The two series are inverse. |

`media_worker_activity_enabled` is a complementary gauge emitted on **every** worker pod regardless of activity set:

| Metric                          | Type  | Labels     | Description                                                                                                                                                                             |
| ------------------------------- | ----- | ---------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `media_worker_activity_enabled` | gauge | `activity` | `1` if this pod has the named activity enabled, `0` otherwise. One series per known activity. Use `sum by (activity) (media_worker_activity_enabled == 1)` for per-activity pod counts. |

`media_worker_idle_exit_seconds_remaining` is emitted **only when `WORKER_IDLE_EXIT_AFTER` is set to a positive duration** (see [configuration.md](configuration.md#worker)). On workers where the feature is disabled, the gauge is not registered.

| Metric                                     | Type  | Unit    | Labels | Description                                                                                                                                                                                                                             |
| ------------------------------------------ | ----- | ------- | ------ | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `media_worker_idle_exit_seconds_remaining` | gauge | seconds | —      | Seconds remaining before the worker initiates an idle-exit drain. Held at the configured `WORKER_IDLE_EXIT_AFTER` value while activity- or workflow-task work is in flight (the timer is paused). Reaches `0` immediately before drain. |

### Worker — Temporal SDK

The Temporal Go SDK emits its own set of counters and histograms onto the same `/metrics` endpoint. A few that are especially useful operationally:

| Metric                                                | Type      | Description                                                                                                                                |
| ----------------------------------------------------- | --------- | ------------------------------------------------------------------------------------------------------------------------------------------ |
| `temporal_workflow_endtoend_latency_seconds`          | histogram | Wall-clock time from workflow start to close, tagged by `workflow_type`.                                                                   |
| `temporal_activity_execution_latency_seconds`         | histogram | Wall-clock time inside an activity, tagged by `activity_type` and `workflow_type`. Use `activity_type="Transcode"` for transcode duration. |
| `temporal_activity_schedule_to_start_latency_seconds` | histogram | Time between an activity being scheduled and a worker picking it up — a leading indicator of worker capacity.                              |
| `temporal_request_total`                              | counter   | gRPC requests issued by the SDK to the Temporal frontend.                                                                                  |
| `temporal_long_request_latency_seconds`               | histogram | Latency of long-poll RPCs.                                                                                                                 |

Refer to the [Temporal Go SDK metrics reference](https://docs.temporal.io/references/sdk-metrics) for the full catalogue, since the exact set of instruments depends on the SDK version in use.

### Watcher

| Metric                                      | Type      | Unit    | Description                                                       |
| ------------------------------------------- | --------- | ------- | ----------------------------------------------------------------- |
| `watcher_scans_total`                       | counter   | —       | Per-mapping directory scans completed (carries a `status` label). |
| `watcher_scan_duration_seconds`             | histogram | seconds | Wall-clock duration of each per-mapping directory walk.           |
| `watcher_last_successful_scan_unix_seconds` | gauge     | seconds | Unix timestamp of the most recent successful per-mapping scan.    |
| `watcher_files_discovered_total`            | counter   | —       | Files found during directory scans.                               |
| `watcher_dispatches_total`                  | counter   | —       | Workflow dispatches successfully submitted to Temporal.           |
| `watcher_dispatch_errors_total`             | counter   | —       | Workflow dispatch failures.                                       |
| `watcher_dispatches_skipped_total`          | counter   | —       | Files not dispatched because their previous workflow run failed (carries a `reason` label). |

### Go runtime and process

Both binaries also expose the standard Go runtime (`go_*`) and process (`process_*`) metrics from the Prometheus client library, for example `go_memstats_heap_inuse_bytes`, `go_goroutines` and `process_resident_memory_bytes`.

Compare `process_resident_memory_bytes` with `go_memstats_heap_inuse_bytes` to tell Go heap growth apart from native memory used by FFmpeg and the encoders. Native memory dominates during a transcode (a 2160p software encode needs well over 1 GiB). After each Probe, DetectCrop and Transcode activity the worker asks the C allocator to return freed memory to the operating system, so a worker's RSS should fall back between activities rather than grow with every transcode.

## Tags

### Worker — media workflow application tags

Worker application metrics carry the tags listed below. Per-metric coverage varies because some tags are only knowable later in the run (codec/container after probe; hardware-acceleration and crop only after transcode).

| Tag                     | Values                    | Description                                                                                                                                                                                         |
| ----------------------- | ------------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `media_type`            | `movie`, `show`           | Type of media being processed.                                                                                                                                                                      |
| `mapping_name`          | _(configured watch name)_ | Name of the watch entry that triggered the job.                                                                                                                                                     |
| `source_codec`          | e.g. `h264`, `hevc`       | Video codec of the source file.                                                                                                                                                                     |
| `destination_codec`     | e.g. `hevc`, `copy`       | Video codec written to the output (`copy` when the source was remuxed without re-encode).                                                                                                           |
| `source_container`      | e.g. `matroska,webm`      | Container format of the source file as reported by libavformat (comma-joined list).                                                                                                                 |
| `destination_container` | `mkv`                     | Container format of the output file (always `mkv`).                                                                                                                                                 |
| `hardware_accelerated`  | `true`, `false`           | `true` when at least one video stream was encoded with a hardware encoder (QSV, VAAPI). `false` when the encoder fell back to software (e.g. libx265), even if `MEDIA_HARDWARE_DEVICE_PATH` is set. |
| `crop_applied`          | `true`, `false`           | Whether a crop filter was applied during transcoding.                                                                                                                                               |

| Metric                                               | Application tags                                                                                                                                       |
| ---------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------ |
| `media_workflow_source_duration_seconds`             | `media_type`, `mapping_name`                                                                                                                           |
| `media_workflow_audio_track_count`                   | `media_type`, `mapping_name`                                                                                                                           |
| `media_workflow_subtitle_track_count`                | `media_type`, `mapping_name`                                                                                                                           |
| `media_workflow_commentary_tracks_removed` | `media_type`, `mapping_name` |
| `media_workflow_invalid_files_total`                 | `media_type`, `mapping_name`                                                                                                                           |
| `media_workflow_source_file_size_bytes`              | `media_type`, `mapping_name`, `source_codec`, `destination_codec`, `source_container`, `destination_container`, `hardware_accelerated`, `crop_applied` |
| `media_workflow_destination_file_size_bytes`         | same as `media_workflow_source_file_size_bytes`                                                                                                        |
| `media_workflow_transcode_duration_seconds`          | same as `media_workflow_source_file_size_bytes`                                                                                                        |
| `media_workflow_artwork_fetch_skipped_total`         | _(none)_                                                                                                                                               |
| `media_workflow_import_skipped_not_in_library_total` | `media_type`, `mapping_name`                                                                                                                           |
| `media_workflow_import_skipped_not_upgrade_total`    | `media_type`, `mapping_name`                                                                                                                           |
| `media_workflow_transcode_corrupt_packets_skipped_total` | `media_type`, `mapping_name` |
| `media_workflow_metrics_errors_total`                | _(none)_                                                                                                                                               |
| `media_workflow_sync_streams_checked_total`          | `media_type`, `mapping_name`, `stream_type`, `outcome`                                                                                                 |
| `media_workflow_subtitle_sync_correction_seconds`    | `media_type`, `mapping_name`, `scale`                                                                                                                  |
| `media_workflow_sync_flagged_files_total`            | `media_type`, `mapping_name`, `reason`                                                                                                                 |
| `media_workflow_subtitle_sync_speech_unusable_files_total` | `media_type`, `mapping_name` |
| `media_workflow_output_duration_mismatch_total`      | `media_type`, `mapping_name`                                                                                                                           |

### Worker — Temporal SDK tags

Every metric the worker emits — including the application metrics above — additionally carries the SDK-injected tags below. Use them to filter per namespace, per task queue, or per workflow/activity type when you have multiple workers writing to the same Prometheus.

| Tag             | Description                                                                         |
| --------------- | ----------------------------------------------------------------------------------- |
| `namespace`     | The Temporal namespace the worker is connected to.                                  |
| `task_queue`    | The Temporal task queue the worker polls.                                           |
| `activity_type` | Name of the activity that emitted the metric (present on activity-emitted metrics). |
| `workflow_type` | Name of the workflow type (present on workflow-emitted SDK metrics).                |

### Watcher tags

All watcher metrics carry `mapping_name`. `watcher_files_discovered_total`, `watcher_dispatches_total`, `watcher_dispatch_errors_total`, and `watcher_dispatches_skipped_total` additionally carry `media_type`. `watcher_scans_total` carries a `status` label (`success` or `error`). `watcher_dispatches_skipped_total` carries a `reason` label: `backoff` (the file is waiting out its retry backoff) or `quarantined` (the file's workflow kept failing or failed with a non-retryable error; it is not dispatched again until the file changes). See [Failed-file retries and quarantine](configuration.md#failed-file-retries-and-quarantine).

## High-cardinality labels

Set `METRICS_HIGH_CARDINALITY_LABELS=true` on the worker to attach per-item identification labels to the histograms that already carry the full transcode tag set (`media_workflow_source_file_size_bytes`, `media_workflow_destination_file_size_bytes`, `media_workflow_transcode_duration_seconds`):

| Label            | Applies to               | Description                         |
| ---------------- | ------------------------ | ----------------------------------- |
| `id`             | all                      | Library item ID from Radarr/Sonarr. |
| `title`          | all                      | Title of the movie or episode.      |
| `year`           | all                      | Release year.                       |
| `series_title`   | shows (empty for movies) | Series title.                       |
| `season_number`  | shows (empty for movies) | Season number.                      |
| `episode_number` | shows (empty for movies) | Episode number.                     |

When enabled, those three histograms carry the full set of six labels on every observation. For movie observations, the show-only labels (`series_title`, `season_number`, `episode_number`) are present with empty-string values so the label set stays consistent across observations.

These labels significantly increase the cardinality of your metrics. Enable them only if your metrics backend can handle the volume and you need per-item drill-down. If the Radarr/Sonarr metadata lookup required to populate them fails, the run proceeds without high-cardinality tags and `media_workflow_metrics_errors_total` is incremented.

## Logging

Both binaries write plain-text logs to stderr. Set `LOG_LEVEL` to one of `debug`, `info`, `warn`, or `error` (default: `info`).

Temporal Go SDK internal log lines are forwarded through the same handler, so `LOG_LEVEL` controls SDK verbosity as well as application verbosity. At `info` and above the SDK is generally quiet; setting `LOG_LEVEL=debug` surfaces SDK debug messages alongside application debug output.
