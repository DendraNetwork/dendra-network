# dendra-exporter

`dendra-exporter` turns the reports of the miner-health watch into metrics for Prometheus, so the
miner shows on the same screens as the rest of the machine. It reads files and runs nothing.

## What it reads

The Go miner writes `miner-health.last.json` beside its status file after the hourly health check.
Give the exporter read access to each miner's report.

The files are read again at each scrape, so a new report shows at the next scrape. A file larger
than 1 MiB is refused. A field that a report leaves out, writes as `null`, or writes with the
wrong type is not a zero: its series is left out.

A file that cannot be read (missing, too large, not JSON) serves no slot series, because its slot
number cannot be read; it raises `dendra_miner_health_read_errors_total` for that file. When two files
name the same slot, the first one given wins and the other is logged.

## Build

    cd chain && go build ./cmd/dendra-exporter

## Run

For reports mounted under `/reports`, use one file or a directory per card.

    dendra-exporter -file /reports/miner-health.last.json
    dendra-exporter -glob '/reports/*/miner-health.last.json'

Both flags repeat. The patterns of `-glob` are matched again at each scrape, so the report of a
new card shows by itself. The metrics are served at `http://127.0.0.1:9478/metrics`; the address
changes with `-listen`. The exporter listens on the loopback address by default: Prometheus, on
the same machine, reads it there. The metrics name the report files that failed to read, so open
a wider address only on a network you control. Every other path answers 404.

## The Prometheus job

    scrape_configs:
      - job_name: dendra-miner
        scrape_interval: 1m
        static_configs:
          - targets: ['127.0.0.1:9478']

## The metrics

Every miner metric carries the `slot` it describes.

| Metric | Type | Value |
|---|---|---|
| `dendra_miner_health_up` | gauge | 1 when the report of the slot was read and parsed |
| `dendra_miner_health_rc` | gauge | 0 ok, 1 a problem is standing, 2 not everything measured |
| `dendra_miner_health_checks` | gauge | the counts of the report summary, label `state` |
| `dendra_miner_health_check` | gauge | one check of the host list, labels `id` and `name`: 0 ok, 1 ko, 2 unmeasured |
| `dendra_miner_health_generated_timestamp_seconds` | gauge | when the report was generated |
| `dendra_miner_health_schedule_period_seconds` | gauge | the period of the kit schedule |
| `dendra_miner_health_selftest_rc` | gauge | the rc of the self-test, when the report holds it |
| `dendra_miner_health_judge_role` | gauge | 1 for the label `word`, when the report holds a judge role |
| `dendra_miner_health_read_errors_total` | counter | failed reads since the start, label `file` |

The age of a report is left to Prometheus: `time() - dendra_miner_health_generated_timestamp_seconds`.
