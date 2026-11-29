"""Collect Go benchmark samples and check benchstat's CSV reports."""

import csv
import json
import re
import sys
from collections import defaultdict, namedtuple
from decimal import Decimal

Measurement = namedtuple("Measurement", "unit package name base head delta")


def samples(names_path):
    """Extract benchmark rows and record their unsuffixed Go names."""
    active = {}
    headers = defaultdict(dict)
    pending = {}
    names = {}
    last_package = None
    result_prefix = re.compile(r"Benchmark\S* *\t")
    for line in sys.stdin:
        event = json.loads(line)
        package = event.get("Package")
        if event["Action"] == "run":
            if result_prefix.search(pending.get(package, "")):
                sys.exit(f"ERROR incomplete benchmark output in {package}: {pending[package]!r}")
            active[package] = event["Test"]
        if event["Action"] != "output":
            continue

        # Go may send the benchmark name and the measurements as separate
        # output events. Reassemble each package's physical output lines.
        output = pending.pop(package, "")
        if event.get("OutputType") != "frame":
            output += event["Output"]
            if not output.endswith("\n"):
                pending[package] = output
                continue
        output = output.removesuffix("\n")
        key, _, value = output.partition(": ")
        if key in ("goos", "goarch", "cpu") and value and package not in active:
            headers[package][key] = value

        # Go separates the benchmark name from its measurements with a tab.
        # The run event also tells us what the name was before CPU suffixing.
        result = result_prefix.search(output)
        if not result:
            continue
        name = result[0].rstrip()
        benchmark = active.get(package, "")
        suffix = name.removeprefix(benchmark)
        if (result.start() != 0 or not benchmark.startswith("Benchmark")
                or not name.startswith(benchmark)
                or (suffix and not re.fullmatch(r"-(?:[2-9]|[1-9][0-9]+)", suffix))):
            sys.exit(f"ERROR malformed benchmark output in {package}: {output!r}")

        if package != last_package:
            # The JSON stream can interleave packages. Restore the benchstat
            # headers whenever the stream switches to a different package.
            for key in ("goos", "goarch", "cpu"):
                print(f"{key}: {headers[package].get(key, '')}")
            print(f"pkg: {package}")
            last_package = package
        print(output)
        names[package, name.removeprefix("Benchmark"), benchmark] = None

    for package, output in pending.items():
        if result_prefix.search(output):
            sys.exit(f"ERROR incomplete benchmark output in {package}: {output!r}")

    with open(names_path, "a", encoding="utf-8") as names_file:
        for entry in names:
            print(*entry, sep="\t", file=names_file)


def measurements(path):
    """Yield rows with measurements from both revisions, significant or not."""
    package = unit = ""
    paired = False
    with open(path, encoding="utf-8", newline="") as report:
        for row in csv.reader(report, strict=True):
            if len(row) <= 1:
                unit = ""
                paired = False
                if row and row[0].startswith("pkg: "):
                    package = row[0][5:]
                continue
            if row[0] == "" and row[1] in ("base", "head"):
                paired = row[1:4] == ["base", "", "head"]
                continue
            if row[0] == "" and row[2:3] == ["CI"]:
                unit = row[1]
                continue
            if (paired and unit in ("sec/op", "allocs/op") and row[0] != "geomean"
                    and len(row) >= 4 and row[1] and row[3]):
                comparison = row[6] if len(row) > 6 else ""
                counts = re.search(r"(?:^| )n=([0-9]+)(?:\+([0-9]+))?$", comparison)
                if not counts or min(int(counts[1]), int(counts[2] or counts[1])) < 6:
                    sys.exit(f"ERROR {path}: {package} {row[0] or 'Benchmark'} {unit} "
                             f"needs at least 6 samples on each side ({comparison or 'missing count'})")
                yield Measurement(unit, package, row[0], Decimal(row[1]), Decimal(row[3]), row[5])


def percent_increase(row):
    # Pinned benchstat emits '?' for a significant change from a zero baseline.
    if row.delta == "?" and row.base == 0 and row.head > 0:
        return "+Inf%"
    return row.delta


def exceeds_threshold(row, thresholds):
    delta = percent_increase(row)
    return (delta.startswith("+") and delta.endswith("%")
            and Decimal(delta[:-1]) > thresholds[row.unit])


def identity(row):
    return row.package, row.name


def plan(flagged, names_paths):
    if not flagged:
        return

    names = {}
    for path in names_paths:
        with open(path, encoding="utf-8") as names_file:
            for line in names_file:
                package, name, benchmark = line.rstrip("\n").split("\t")
                if names.setdefault((package, name), benchmark) != benchmark:
                    sys.exit(f"ERROR ambiguous benchmark name in {package}: {name!r}")

    groups = defaultdict(set)
    for row in flagged:
        benchmark = names.get(identity(row))
        if not benchmark:
            sys.exit(f"ERROR cannot make a confirmation pattern for {row.package!r} {row.name!r}")
        *parents, leaf = benchmark.split("/")
        groups[row.package, tuple(parents)].add(leaf)

    for (package, parents), leaves in sorted(groups.items()):
        escaped_leaves = [re.escape(leaf) for leaf in sorted(leaves)]
        # Go splits top-level alternations as well as slash-delimited levels.
        leaf_pattern = (
            escaped_leaves[0] if len(escaped_leaves) == 1
            else "(?:" + "|".join(escaped_leaves) + ")"
        )
        levels = [re.escape(parent) for parent in parents] + [leaf_pattern]
        pattern = "/".join(f"^{level}$" for level in levels)
        print(package, pattern, sep="\t")


def check(regressions, flagged, confirmation, thresholds):
    flagged_names = {identity(row) for row in flagged}
    confirmed = [row for row in confirmation
                 if row.unit == "sec/op" and identity(row) in flagged_names
                 and percent_increase(row) not in ("", "?")]
    missing = flagged_names - {identity(row) for row in confirmed}
    for package, name in sorted(missing):
        print(f"ERROR confirmation did not re-measure {package} {name or 'Benchmark'} "
              "on both base and head with a usable timing comparison",
              file=sys.stderr)

    regressions.extend(row for row in confirmed if exceeds_threshold(row, thresholds))
    for row in dict.fromkeys(regressions):
        print(f"REGRESSION {row.package} {row.name or 'Benchmark'} {row.unit}: "
              f"{percent_increase(row)} (threshold {thresholds[row.unit]}%)")
    return bool(missing or regressions)


def main():
    if len(sys.argv) == 3 and sys.argv[1] == "samples":
        samples(sys.argv[2])
        return 0
    alloc_threshold, time_threshold, initial, action, *rest = sys.argv[1:]
    thresholds = {"allocs/op": Decimal(alloc_threshold), "sec/op": Decimal(time_threshold)}
    regressions = [row for row in measurements(initial) if exceeds_threshold(row, thresholds)]
    flagged = [row for row in regressions if row.unit == "sec/op"]
    if action == "plan":
        plan(flagged, rest)
        return 0
    confirmation, = rest
    return check(
        [row for row in regressions if row.unit == "allocs/op"],
        flagged,
        measurements(confirmation) if confirmation else (),
        thresholds,
    )


if __name__ == "__main__":
    sys.exit(main())
