"""Run the recovery demo in disposable Docker Compose containers."""

import argparse
import json
import statistics
import subprocess
import sys
import uuid
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
TEST_NAME = "TestMySQLRecoveryDemo"
SCENARIOS = {"LostReply": "lost_reply", "Reconnect": "reconnect"}
REPORT_MARKER = "RECOVERY_DEMO "


def summarize(output, runs):
    samples = {scenario: [] for scenario in SCENARIOS.values()}
    passes = {scenario: 0 for scenario in SCENARIOS.values()}
    for line in output.splitlines():
        try:
            event = json.loads(line)
        except json.JSONDecodeError:
            continue
        parent, _, subtest = event.get("Test", "").partition("/")
        if parent != TEST_NAME or subtest not in SCENARIOS:
            continue
        scenario = SCENARIOS[subtest]
        if event["Action"] == "pass":
            passes[scenario] += 1
        if event["Action"] == "output" and REPORT_MARKER in event["Output"]:
            sample = json.loads(event["Output"].split(REPORT_MARKER, 1)[1])
            if sample.pop("scenario") != scenario:
                raise ValueError(f"Wrong scenario in report: {subtest}")
            samples[scenario].append(sample)

    if any(passes[name] != runs or len(samples[name]) != runs for name in samples):
        raise ValueError(f"Expected {runs} measured passes per scenario, got {passes}")

    def milliseconds(field):
        values = [sample[field] / 1000 for sample in samples["reconnect"]]
        return {"min": min(values), "median": statistics.median(values), "max": max(values)}

    return {
        "setup": {
            "database": "MySQL 8.4.8",
            "server_instances": 1,
            "redis": "disabled",
            "connector": "controlled test peer",
            "model_calls": 0,
            "clients": "local HTTP and WebSocket test clients",
        },
        "runs_per_scenario": runs,
        "lost_reply": {
            "passed": passes["lost_reply"],
            "duplicate_starts": sum(sample["duplicate_starts"] for sample in samples["lost_reply"]),
            "samples": samples["lost_reply"],
        },
        "reconnect": {
            "passed": passes["reconnect"],
            "disconnected_to_restored_ms": milliseconds("disconnected_to_restored_us"),
            "reconnect_to_restored_ms": milliseconds("reconnect_to_restored_us"),
            "samples": samples["reconnect"],
        },
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--runs", type=int, default=3, help="repetitions per scenario, from 1 to 20")
    parser.add_argument("--output", type=Path, help="also write the JSON report to a new file")
    args = parser.parse_args()
    if not 1 <= args.runs <= 20:
        parser.error("--runs must be between 1 and 20")
    if args.output and args.output.exists():
        parser.error("--output must point to a new file")

    project = "aa-recovery-" + uuid.uuid4().hex[:12]
    compose = ["docker", "compose", "--ansi", "never", "-f", "compose.recovery-demo.yaml", "-p", project]
    try:
        result = subprocess.run(
            compose + [
                "run", "--build", "--rm", "-T", "demo", "go", "test", "-json",
                "-run", f"^{TEST_NAME}$", f"-count={args.runs}", "./internal/server",
            ],
            cwd=ROOT, stdout=subprocess.PIPE, text=True, encoding="utf-8", errors="replace",
        )
        if result.returncode:
            for line in result.stdout.splitlines():
                try:
                    event = json.loads(line)
                except json.JSONDecodeError:
                    print(line, file=sys.stderr)
                else:
                    if event.get("Action") == "output":
                        print(event["Output"], end="", file=sys.stderr)
            raise SystemExit(f"Recovery demo failed with exit code {result.returncode}")
        report = summarize(result.stdout, args.runs)
    finally:
        subprocess.run(
            compose + ["down", "--volumes", "--remove-orphans", "--rmi", "local"],
            cwd=ROOT, check=True, stdout=sys.stderr,
        )

    output = json.dumps(report, indent=2) + "\n"
    if args.output:
        with args.output.open("x", encoding="utf-8") as file:
            file.write(output)
    print(output, end="")


if __name__ == "__main__":
    main()
