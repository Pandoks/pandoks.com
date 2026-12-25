import argparse
import csv
import json
import math
import statistics
import sys
from pathlib import Path

BASELINE = "baseline"
VARIANTS = ("baseline", "cilium", "host-gw", "http", "reuse", "pool")
TRIALS = (1, 2, 3, 4, 5, 6)
REQUIRED_KEYS = (
    "variant",
    "trial",
    "started",
    "cluster",
    "databases",
    "edge",
    "targets",
    "services",
    "measurements",
    "failover",
    "controls",
)
FAILOVER_KEYS = (
    "endpoint_removed_ms",
    "endpoint_replaced_ms",
    "errors",
    "sampling_gap_p50_ms",
    "sampling_gap_max_ms",
)
FAILOVER_PHASES = ("before", "during", "after")
FAILOVER_PHASE_KEYS = ("errors", "p50_ms", "max_ms")
HTTP_OMITTED_METRICS = frozenset(
    ("ingress_handshake", f"tls_handshake_{stat}_us") for stat in ("mean", "p50", "p99")
)
COLUMNS = (
    "workload",
    "metric",
    "variant",
    "n",
    "trial_mean",
    "trial_p50",
    "trial_p99",
    "trial_stdev",
    "diff_vs_baseline",
    "pct_vs_baseline",
    "paired_higher",
    "paired_lower",
    "paired_equal",
)


def reject_nonfinite(token):
    raise ValueError(f"non-finite JSON constant: {token}")


def reject_duplicate_keys(pairs):
    mapping = {}
    for key, value in pairs:
        if key in mapping:
            raise ValueError(f"duplicate JSON key: {key}")
        mapping[key] = value
    return mapping


def require_number(value, label):
    if isinstance(value, bool) or not isinstance(value, (int, float)) or not math.isfinite(value):
        raise ValueError(f"{label} must be a finite number, got {value!r}")
    return float(value)


def extract_failover(failover, label):
    try:
        values = {key: failover[key] for key in FAILOVER_KEYS}
        for phase in FAILOVER_PHASES:
            for key in FAILOVER_PHASE_KEYS:
                values[f"{phase}_{key}"] = failover["phases"][phase][key]
        interruption = failover["interruption"]
    except (KeyError, TypeError) as error:
        raise ValueError(f"{label}: missing failover evidence: {error}") from error

    metrics = {k: require_number(value, f"{label}: failover.{k}") for k, value in values.items()}
    phase_errors = metrics["before_errors"] + metrics["during_errors"] + metrics["after_errors"]
    if (
        metrics["errors"] < 0
        or phase_errors != metrics["errors"]
        or (metrics["errors"] == 0) != (interruption is None)
    ):
        raise ValueError(f"{label}: failover.errors inconsistent with phases or interruption")
    return metrics


def extract_software(record, label):
    try:
        return {
            "tools": record["controls"]["tools_image_id"],
            "databases": sorted({pod["image"] for pod in record["databases"]["pods"].values()}),
            "haproxy": sorted({pod["haproxy"] for pod in record["edge"]["controllers"].values()}),
        }
    except (AttributeError, KeyError, TypeError) as error:
        raise ValueError(f"{label}: missing software evidence: {error}") from error


def load_series(path):
    lines = path.read_text(encoding="utf-8").splitlines()
    if not lines:
        raise ValueError(f"{path}: input file is empty")
    seen_cells, seen_clusters = set(), set()
    series: dict[tuple[str, str], dict[tuple[str, int], float]] = {}
    expected_software = None
    for line_number, line in enumerate(lines, start=1):
        label = f"{path}:{line_number}"
        if not line.strip():
            raise ValueError(f"{label}: blank line")
        record = json.loads(
            line, parse_constant=reject_nonfinite, object_pairs_hook=reject_duplicate_keys
        )
        if not isinstance(record, dict) or any(key not in record for key in REQUIRED_KEYS):
            raise ValueError(f"{label}: missing required keys")
        variant, trial = record["variant"], record["trial"]
        if variant not in VARIANTS or type(trial) is not int or trial not in TRIALS:
            raise ValueError(f"{label}: invalid variant/trial ({variant!r}, {trial!r})")
        cluster = record["cluster"]
        cluster_name = cluster.get("name") if isinstance(cluster, dict) else None
        if not isinstance(cluster_name, str) or not cluster_name.strip():
            raise ValueError(f"{label}: missing cluster.name")
        cell = (variant, trial)
        if cell in seen_cells or cluster_name in seen_clusters:
            raise ValueError(f"{label}: duplicate run {cell} or cluster {cluster_name!r}")
        seen_cells.add(cell)
        seen_clusters.add(cluster_name)

        software = extract_software(record, label)
        expected_software = expected_software or software
        if software != expected_software:
            raise ValueError(f"{label}: software changed: {software} != {expected_software}")

        measurements = record["measurements"]
        if not isinstance(measurements, dict) or not measurements:
            raise ValueError(f"{label}: measurements must be a non-empty object")
        for workload, metrics in measurements.items():
            if not isinstance(workload, str) or not workload.strip() or workload == "failover":
                raise ValueError(f"{label}: invalid workload {workload!r}")
            if not isinstance(metrics, dict) or not metrics:
                raise ValueError(f"{label}: invalid metrics object for {workload!r}")
            for metric, value in metrics.items():
                if not isinstance(metric, str) or not metric.strip():
                    raise ValueError(f"{label}: invalid metric name in {workload!r}")
                series.setdefault((workload, metric), {})[cell] = require_number(
                    value, f"{label}: {workload}.{metric}"
                )
        for metric, value in extract_failover(record["failover"], label).items():
            series.setdefault(("failover", metric), {})[cell] = value

    all_cells = {(variant, trial) for variant in VARIANTS for trial in TRIALS}
    if missing_runs := sorted(all_cells - seen_cells):
        raise ValueError(f"missing {len(missing_runs)} runs: {missing_runs}")
    http_cells = {("http", trial) for trial in TRIALS}
    for key, values in sorted(series.items()):
        missing = all_cells - set(values)
        if missing and not (key in HTTP_OMITTED_METRICS and missing == http_cells):
            raise ValueError(
                f"incomplete coverage for {key[0]}.{key[1]}: missing {sorted(missing)}"
            )
    return series


def format_number(value):
    if value is None:
        return ""
    if value == 0:
        return "0"
    return f"{value:.6g}" if abs(value) < 1e-4 else f"{value:.6f}".rstrip("0").rstrip(".")


def summarize(series):
    rows = []
    for workload, metric in sorted(series):
        by_cell = series[(workload, metric)]
        baseline = [by_cell[(BASELINE, trial)] for trial in TRIALS]
        baseline_mean = statistics.mean(baseline)
        for variant in VARIANTS:
            if (variant, TRIALS[0]) not in by_cell:
                continue
            values = [by_cell[(variant, trial)] for trial in TRIALS]
            mean = statistics.mean(values)
            diff = mean - baseline_mean
            pct = None if baseline_mean == 0 else (diff / baseline_mean) * 100
            deltas = [v - b for v, b in zip(values, baseline, strict=True)]
            rows.append(
                (
                    workload,
                    metric,
                    variant,
                    len(values),
                    format_number(mean),
                    format_number(statistics.median(values)),
                    format_number(statistics.quantiles(values, n=100, method="inclusive")[-1]),
                    format_number(statistics.stdev(values)),
                    format_number(diff),
                    format_number(pct),
                    sum(delta > 0 for delta in deltas),
                    sum(delta < 0 for delta in deltas),
                    sum(delta == 0 for delta in deltas),
                )
            )
    return rows


def main(argv=None):
    parser = argparse.ArgumentParser(description="Aggregate raw.jsonl into summary.csv.")
    parser.add_argument("input", type=Path, help="Path to raw.jsonl")
    parser.add_argument("output", type=Path, nargs="?", help="Output summary.csv path")
    args = parser.parse_args(argv)
    output_path = args.output or args.input.with_name("summary.csv")
    if output_path.exists():
        raise FileExistsError(f"refusing to overwrite existing file: {output_path}")
    rows = summarize(load_series(args.input))
    output_path.parent.mkdir(parents=True, exist_ok=True)
    with output_path.open("x", encoding="utf-8", newline="") as handle:
        writer = csv.writer(handle, lineterminator="\n")
        writer.writerow(COLUMNS)
        writer.writerows(rows)
    return 0


if __name__ == "__main__":
    try:
        raise SystemExit(main())
    except (OSError, ValueError) as error:
        print(f"error: {error}", file=sys.stderr)
        raise SystemExit(1) from None
