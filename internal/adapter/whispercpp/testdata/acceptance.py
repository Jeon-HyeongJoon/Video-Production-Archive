"""Exercise the archive-media executable against a pinned Korean reference set.

See docs/design/13-archive-intake.md for the manifest and evidence contract.
Requires Python 3.11+ and psutil. Only the new evidence directory is written.
"""
import argparse
import hashlib
import json
import math
import os
from pathlib import Path
import platform
import subprocess
import threading
import time
import unicodedata
import wave

import psutil


def require(condition, reason):
    if not condition:
        raise ValueError(reason)


def digest(file):
    with file.open("rb") as stream:
        return hashlib.file_digest(stream, "sha256").hexdigest()


def write_json(file, data):
    file.write_text(json.dumps(data, ensure_ascii=False, indent=2), encoding="utf-8")


def normalize(text):
    return "".join(c for c in unicodedata.normalize("NFC", text).lower() if c.isalnum())


def error_count(reference, hypothesis):
    # Myers bit-vector Levenshtein distance. Python integers span the entire
    # reference, keeping the hour-long measurement practical without a matrix.
    if not reference:
        return len(hypothesis)
    masks = {}
    for index, char in enumerate(reference):
        masks[char] = masks.get(char, 0) | (1 << index)
    score = len(reference)
    high = 1 << (score - 1)
    positive, negative = ~0, 0
    for char in hypothesis:
        eq = masks.get(char, 0)
        vertical = eq | negative
        horizontal = (((eq & positive) + positive) ^ positive) | eq
        plus = negative | ~(horizontal | positive)
        minus = positive & horizontal
        score += bool(plus & high) - bool(minus & high)
        plus = (plus << 1) | 1
        positive = (minus << 1) | ~(vertical | plus)
        negative = plus & vertical
    return score


def score(text, segments):
    reference = normalize(text)
    require(reference and any("가" <= c <= "힣" for c in reference), "missing Korean reference")
    hypothesis = normalize(" ".join(segment["text"] for segment in segments))
    errors = error_count(reference, hypothesis)
    return {"edits": errors, "characters": len(reference), "cer": errors / len(reference)}


def run_operation(cli, config, work, spec, target, attempt, interrupt=False):
    # Each attempt is a new OS process. Only the private checkpoint directory
    # persists between an interrupted attempt and the retry of the same target.
    started = time.monotonic()
    specification = work / "spec.json"
    write_json(specification, spec)
    chunks = []
    peak = 0
    stopped = threading.Event()
    trace = work / f"{target.name}.attempt-{attempt}.jsonl"
    with trace.open("x", encoding="utf-8") as log, subprocess.Popen(
        [cli, "execute", "--config", config, "--spec", specification, "--execution-token", str(attempt)],
        stdout=subprocess.PIPE, stderr=subprocess.PIPE, encoding="utf-8",
    ) as process:
        parent = psutil.Process(process.pid)

        def measure():
            nonlocal peak
            while not stopped.wait(0.05):
                try:
                    for child in parent.children(recursive=True):
                        memory = child.memory_info()
                        peak = max(peak, getattr(memory, "peak_wset", memory.rss))
                except psutil.NoSuchProcess:
                    pass

        meter = threading.Thread(target=measure)
        meter.start()
        killed = False
        try:
            for line in process.stderr:
                event = json.loads(line)
                update = event.get("update", {})
                if update.get("status") not in ("STARTED", "COMPLETED"):
                    continue
                chunks.append({key: update[key] for key in
                               ("chunk_index", "chunk_count", "source_start_millis", "source_end_millis", "status")})
                print(json.dumps({"at": event["observed_at"], **chunks[-1]}), file=log, flush=True)
                if interrupt and not killed and update["status"] == "COMPLETED" and update["chunk_index"] == 1:
                    require(update["chunk_count"] > 1, "restart requires multiple chunks")
                    children = parent.children(recursive=True)
                    parent.kill()
                    for child in children:
                        try:
                            child.kill()
                        except psutil.NoSuchProcess:
                            pass
                    killed = True
            response = process.stdout.read()
            code = process.wait()
        finally:
            stopped.set()
            meter.join()
        print(json.dumps({"exit": code, "seconds": time.monotonic() - started, "peak_child_bytes": peak}), file=log)
    result = {"seconds": time.monotonic() - started, "peak_child_bytes": peak, "chunks": chunks,
              "exit": code, "execution_token": attempt}
    if interrupt:
        require(killed and code != 0 and not target.exists(), "interruption did not prevent publication")
    else:
        require(code == 0, f"archive-media failed ({code}): {response[:500]}")
        receipt = json.loads(response)
        require(receipt["success"] and len(receipt["outputs"]) == 1, "missing verified output")
        result["sha256"] = digest(target)
        require(result["sha256"] == receipt["outputs"][0]["checksum"], "receipt and file differ")
    return result


def spec(operation, profile, inputs, output):
    return {"job_id": "quality", "template_name": "archive-transcription", "step_id": operation.lower(),
            "operation": operation, "profile_reference": profile,
            "parameters": {"organization_decision_id": "quality", "workspace_drive_id": "test", "input_revision": 1},
            "inputs": [inputs], "outputs": [output]}


def check_ranges(events, duration):
    completed = [e for e in events if e["status"] == "COMPLETED"]
    start = 0
    for index, e in enumerate(completed, 1):
        end = e["source_end_millis"]
        require(e["chunk_index"] == index and e["chunk_count"] == len(completed)
                and e["source_start_millis"] == start and 0 < end-start <= 900_000, "invalid chunk coverage")
        start = end
    require(start == duration, "chunk coverage differs from actual PCM duration")


def run_sample(cfg, base, work, sample, long_run, smoke):
    work.mkdir()
    output = work / "outputs"
    output.mkdir()
    source = (base / sample["media"]).resolve(strict=True)
    truth = (base / sample["truth"]).resolve(strict=True)
    source_sum, truth_sum = digest(source), digest(truth)
    require(source_sum == sample["media_sha256"] and truth_sum == sample["truth_sha256"], "corpus digest mismatch")
    require(smoke or sample["reviewer"].strip(), "missing human reference reviewer")
    reference = truth.read_text(encoding="utf-8-sig")
    model = Path(cfg["model"]).resolve(strict=True)
    tools = {name: {"executable": cfg[name], "version": cfg[name + "_version"]}
             for name in ("ffmpeg", "ffprobe", "whispercpp")}
    tools["whispercpp"].update({"model_storage_id": "models", "model_relative_path": model.name,
                                "profile": {"id": "event-ko", "version": 1, "language": "ko",
                                            "model_id": cfg["model_id"], "thread_count": cfg["threads"]}})
    config = work / "media.yaml"
    roots = [{"storage_id": key, "root": str(p)} for key, p in
             (("source", source.parent), ("work", work), ("models", model.parent))]
    write_json(config, {"schema_version": 1, "media": {"id": cfg["worker"], "storage_roots": roots, "tools": tools}})
    result = {"source_sha256": source_sum, "truth_sha256": truth_sum, "condition": sample["condition"]}
    if not smoke:
        result["reviewer"] = sample["reviewer"]
    for variant in (("enhanced",) if long_run else ("raw", "enhanced")):
        pcm = output / (variant + ".wav")
        start = time.monotonic()
        if variant == "raw":
            subprocess.run([cfg["ffmpeg"], "-v", "error", "-nostdin", "-i", source, "-vn", "-ac", "1",
                            "-ar", "16000", "-c:a", "pcm_s16le", "-threads", "2", pcm], check=True)
        else:
            extract = spec("EXTRACT_SPEECH_AUDIO", "speech-ko-enhanced-16k@v1",
                           {"original_asset_id": "asset", "artifact_id": "video", "kind": "RENDITION",
                            "storage_id": "source", "relative_path": source.name, "checksum": source_sum},
                           {"original_asset_id": "asset", "id": "pcm", "kind": "AUDIO",
                            "storage_id": "work", "relative_path": pcm.relative_to(work).as_posix()})
            run_operation(cfg["cli"], config, work, extract, pcm, 1)
        extract_seconds = time.monotonic() - start
        with wave.open(str(pcm), "rb") as wav:
            require((wav.getnchannels(), wav.getframerate(), wav.getsampwidth()) == (1, 16000, 2), "PCM format")
            duration = wav.getnframes() * 1000 // 16000
        require(not long_run or duration >= 3_600_000, "long sample must span at least one hour")
        pcm_sum = digest(pcm)

        def transcribe(name, token, interrupted=False):
            target = output / (name + ".json")
            stt = spec("TRANSCRIBE_AUDIO", "event-ko@v1",
                       {"original_asset_id": "asset", "artifact_id": "pcm", "kind": "AUDIO", "storage_id": "work",
                        "relative_path": pcm.relative_to(work).as_posix(), "checksum": pcm_sum},
                       {"original_asset_id": "asset", "id": "transcript", "kind": "TRANSCRIPT", "storage_id": "work",
                        "relative_path": target.relative_to(work).as_posix()})
            return run_operation(cfg["cli"], config, work, stt, target, token, interrupted)

        clean = transcribe(variant, 1)
        check_ranges(clean["chunks"], duration)
        content = json.loads((output / (variant + ".json")).read_text(encoding="utf-8"))["content"]
        segments = content["segments"]
        require(content["language"] == "ko" and segments, "missing Korean transcript")
        previous = 0
        for i, segment in enumerate(segments, 1):
            require(segment["sequence"] == i and previous <= segment["start_millis"] < segment["end_millis"] <= duration,
                    "invalid global segment timeline")
            previous = segment["end_millis"]
        clean.update(score(reference, segments))
        clean.update({"extract_seconds": extract_seconds, "pcm_sha256": pcm_sum, "duration_ms": duration,
                      "segment_count": len(segments)})
        result[variant] = clean
        if long_run:
            stopped = transcribe("resumed", 2, True)
            resumed = transcribe("resumed", 3)
            result.update({"interrupted": stopped, "resumed": resumed})
            check_ranges(resumed["chunks"], duration)
            require(clean["sha256"] == resumed["sha256"], "restart changed transcript bytes or timestamps")
            def starts(run):
                return [e["chunk_index"] for e in run["chunks"] if e["status"] == "STARTED"]
            count = clean["chunks"][0]["chunk_count"]
            require(starts(clean) == list(range(1, count + 1)) and starts(resumed) == list(range(2, count + 1)),
                    "restart did not reuse exactly the verified prefix")
            anchors = sample["anchors"]
            thirds = set()
            clean["anchor_scores"] = []
            for anchor in anchors:
                left, right = anchor["start_ms"], anchor["end_ms"]
                require(0 <= left < right <= duration, "reference anchor outside input")
                thirds.add(min(2, ((left+right)//2) * 3 // duration))
                cues = [s for s in segments if left <= (s["start_millis"]+s["end_millis"])//2 < right]
                clean["anchor_scores"].append(dict(start_ms=left, end_ms=right, matched_segments=len(cues),
                                                   **score(anchor["text"], cues)))
            require(thirds == {0, 1, 2}, "need reference windows in the first, middle and last third")
        require(digest(pcm) == pcm_sum, "PCM changed")
    require(digest(source) == source_sum and digest(truth) == truth_sum, "source or reference changed")
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("mode", choices=["long", "quality", "smoke", "smoke-long"])
    parser.add_argument("manifest", type=Path)
    parser.add_argument("evidence", type=Path, help="new directory on a scratch disk")
    args = parser.parse_args()
    cfg = json.loads(args.manifest.read_text(encoding="utf-8-sig"))
    smoke = args.mode.startswith("smoke")
    long_run = args.mode in ("long", "smoke-long")
    require(args.mode != "long" or os.name == "nt", "TRN-003 requires the isolated Windows Worker")
    require(cfg["samples"], "empty corpus")
    require(digest(Path(cfg["model"])) == cfg["model_sha256"], "model digest mismatch")
    if args.mode == "quality":
        require({"quiet", "background", "distant"}.issubset({s["condition"] for s in cfg["samples"]}),
                "missing representative condition")
        require(len({s["media_sha256"] for s in cfg["samples"]}) == len(cfg["samples"]), "repeated input")
    if args.mode == "long":
        require(math.isfinite(cfg["max_cer"]) and cfg["max_cer"] >= 0, "missing pre-agreed CER threshold")
    evidence = args.evidence.resolve()
    evidence.mkdir(parents=True, exist_ok=False)
    report = {"mode": args.mode, "platform": platform.platform(), "worker": cfg["worker"],
              "model_id": cfg["model_id"], "model_sha256": cfg["model_sha256"], "profile": "event-ko@v1",
              "threads": cfg["threads"], "manifest_sha256": digest(args.manifest),
              "versions": {name: cfg[name + "_version"] for name in ("whispercpp", "ffmpeg", "ffprobe")},
              "tools": {name: digest(Path(cfg[name])) for name in ("cli", "whispercpp", "ffmpeg", "ffprobe")},
              "samples": [], "passed": False}
    try:
        for i, sample in enumerate(cfg["samples"], 1):
            report["samples"].append(run_sample(cfg, args.manifest.parent, evidence / str(i), sample, long_run, smoke))
        if args.mode == "long":
            report["max_cer"] = cfg["max_cer"]
            for sample in report["samples"]:
                clean = sample["enhanced"]
                require(clean["peak_child_bytes"] > 0, "missing Windows engine memory measurement")
                require(all(row["matched_segments"] for row in clean["anchor_scores"]),
                        "missing transcript in a timed reference window")
                require(all(row["cer"] <= cfg["max_cer"] for row in [clean, *clean["anchor_scores"]]),
                        "ground truth CER exceeded the agreed limit")
        if not long_run:
            for variant in ("raw", "enhanced"):
                scores = [row[variant] for row in report["samples"]]
                report[variant + "_cer"] = sum(s["edits"] for s in scores) / sum(s["characters"] for s in scores)
            if not smoke:
                require(report["enhanced_cer"] <= report["raw_cer"], "preprocessing increased corpus CER")
        require(digest(Path(cfg["model"])) == cfg["model_sha256"], "model changed during measurement")
        for name, identity in report["tools"].items():
            require(digest(Path(cfg[name])) == identity, f"{name} changed during measurement")
        report["passed"] = True
    except (ValueError, OSError, subprocess.SubprocessError) as failure:
        report["failure"] = str(failure)
        raise
    finally:
        write_json(evidence / "report.json", report)


if __name__ == "__main__":
    main()
