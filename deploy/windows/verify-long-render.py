"""Run a recording or an ordered sequence through archive-media on an isolated test disk."""
import argparse
import hashlib
import json
import shutil
import subprocess
import tempfile
import time
from datetime import datetime, timezone
from pathlib import Path


def digest(path):
    with path.open("rb") as stream:
        checksum = hashlib.sha256()
        for block in iter(lambda: stream.read(4 << 20), b""):
            checksum.update(block)
        return checksum.hexdigest()


def write_json(path, value):
    path.write_text(json.dumps(value, ensure_ascii=False, indent=2), encoding="utf-8")


def probe(tool, path):
    return json.loads(subprocess.check_output([
        tool, "-v", "error", "-show_format", "-show_streams", "-show_chapters", "-of", "json", str(path)
    ]))


def video_stream(document):
    return next(s for s in document["streams"] if s["codec_type"] == "video")


def frame_sample(tool, path, start, first):
    args = [tool, "-nostdin", "-v", "error", "-xerror", "-copyts"]
    if not first:
        args.append("-noaccurate_seek")
    args += ["-ss", str(start), "-i", str(path), "-map", "0:v:0", "-fps_mode", "passthrough", "-enc_time_base:v", "1:1000000"]
    if first:
        args += ["-frames:v", "1"]
    data = subprocess.check_output(args + ["-f", "framemd5", "-"], text=True)
    frames = [line for line in data.splitlines() if line and not line.startswith("#")]
    if not frames:
        raise ValueError(f"No video frames decoded from {start}s")
    _, _, pts, duration, size, checksum = [field.strip() for field in frames[-1].split(",")]
    return {"pts_us": int(pts), "duration_us": int(duration), "bytes": int(size), "md5": checksum}


def execute(media, directory, command, spec, report):
    write_json(directory / f"{command}-spec.json", spec)
    started = time.monotonic()
    with (directory / f"{command}-progress.jsonl").open("wb") as progress:
        run = subprocess.run([
            media, command, "-config", str(directory / "media.json"), "-spec", str(directory / f"{command}-spec.json")
        ], stdout=subprocess.PIPE, stderr=progress)
    report["operations"][command] = {"exit_code": run.returncode, "elapsed_seconds": round(time.monotonic() - started, 3)}
    (directory / f"{command}-result.json").write_bytes(run.stdout)
    if run.returncode or not json.loads(run.stdout)["success"]:
        raise RuntimeError(f"{command} failed. See {command}-result.json and {command}-progress.jsonl.")
    return json.loads(run.stdout)


def verify(args, directory, report):
    sources = [p.resolve(strict=True) for p in args.source]
    parents = list(dict.fromkeys(p.parent for p in sources))
    if len(set(sources)) != len(sources):
        raise ValueError("Each clip must be supplied once in its timeline order")
    tools = {}
    for tool in ("ffmpeg", "ffprobe"):
        executable = shutil.which(getattr(args, tool))
        if not executable:
            raise ValueError(f"Executable not found: {getattr(args, tool)}")
        version = subprocess.check_output([executable, "-version"], text=True, encoding="utf-8").splitlines()[0]
        tools[tool] = {"executable": executable, "version": version}
    report["tools"] = {k: v["version"] for k, v in tools.items()}
    media = shutil.which(args.media)
    if not media:
        raise ValueError(f"Executable not found: {args.media}")
    report["media_sha256"] = digest(Path(media))
    storage = [{"storage_id": f"src{i}", "root": str(root)} for i, root in enumerate(parents)]
    storage.append({"storage_id": "dest", "root": str(directory)})
    write_json(directory / "media.json", {"schema_version": 1, "media": {"id": "render-acceptance", "storage_roots": storage, "tools": tools}})
    sequence = len(sources) > 1
    profile = f"archive-1080p-{20 if sequence else 6}mbps@v1"
    clips, markers, inputs = [], [], []
    duration = 0
    max_channels = 0
    for i, source in enumerate(sources):
        doc = probe(args.ffprobe, source)
        video = video_stream(doc)
        max_channels = max([max_channels] + [s.get("channels", 0) for s in doc["streams"] if s["codec_type"] == "audio"])
        length = round(float(doc["format"]["duration"]) * 1000)
        stream_duration = video.get("duration")
        asset = f"ASSET-{i + 1}"
        checksum = digest(source)
        inputs.append({"original_asset_id": asset, "inspection_id": f"INSPECTION-{i + 1}", "original_name": source.name,
                       "storage_id": f"src{parents.index(source.parent)}", "relative_path": source.name, "checksum": checksum,
                       "duration_millis": length, "video_duration_millis": round(float(stream_duration) * 1000) if stream_duration not in (None, "N/A") else 0,
                       "video_codec": video["codec_name"], "width": video["width"], "height": video["height"],
                       "has_audio": any(s["codec_type"] == "audio" for s in doc["streams"])})
        if clips:
            markers.append({"before_clip_id": clips[-1]["original_asset_id"], "after_clip_id": asset, "at_millis": duration})
        clips.append({"original_asset_id": asset, "sequence": i + 1, "in_millis": 0, "out_millis": length})
        duration += length
    report["profile"] = profile
    report["source_duration_ms"] = duration
    report["source_sha256"] = [item["checksum"] for item in inputs]
    # A sequence may stage H.264 and 48 kHz float PCM alongside the final MP4.
    required = (20_192_000 if sequence else 6_192_000) * duration // 8000
    if sequence:
        required += 20_000_000 * duration // 8000 + 48_000 * max_channels * 4 * duration // 1000
    if shutil.disk_usage(directory).free < required * 1.2 + (128 << 20):
        raise ValueError("Insufficient free space in the selected test destination")
    params = {"organization_decision_id": "DECISION-1", "workspace_drive_id": "ACCEPTANCE", "input_revision": 1,
              "source_inputs": inputs, "selected_profile_reference": profile, "archive_storage_id": "dest"}
    if sequence:
        params["source_timeline"] = {"id": "TIMELINE-1", "decision_id": "DECISION-1", "revision": 1, "clips": clips, "markers": markers}
    target = {"id": "RENDITION-1", "kind": "RENDITION", "storage_id": "dest", "relative_path": "result/rendered.mp4"}
    if not sequence:
        target["original_asset_id"] = inputs[0]["original_asset_id"]
    else:
        if len({i["has_audio"] for i in inputs}) > 1:
            raise ValueError("For a sequence, provide clips with compatible audio and video streams")
    outputs = [target]
    if sequence:
        outputs.append({"id": "MARKERS-1", "kind": "CUT_MARKERS", "storage_id": "dest", "relative_path": "result/cut-markers.json"})
    spec = {"job_id": "RENDER-ACCEPTANCE", "step_id": "sequence_render" if sequence else "render",
            "template_name": "archive-intake-source-sequence" if sequence else "archive-intake-render-recordings",
            "operation": "RENDER_SOURCE_SEQUENCE" if sequence else "RENDER_RECORDING",
            "profile_reference": profile, "parameters": params, "inputs": inputs, "outputs": outputs}
    render = execute(media, directory, "sequence" if sequence else "render", spec, report)
    video_out = next(item for item in render["outputs"] if item["kind"] == "RENDITION")
    qc_input = {"artifact_id": target["id"], "kind": "RENDITION", "storage_id": "dest", "relative_path": "result/rendered.mp4", "checksum": video_out["checksum"]}
    if not sequence:
        qc_input["original_asset_id"] = inputs[0]["original_asset_id"]
    qc_target = {"id": "QC-1", "kind": "QC_ASSESSMENT", "storage_id": "dest", "relative_path": "qc.json"}
    execute(media, directory, "qc", dict(spec, step_id="qc", operation="QC_RENDITION", inputs=[qc_input], outputs=[qc_target]), report)
    assessment = json.loads((directory / "qc.json").read_bytes())
    checks = {c["kind"]: c for c in assessment["checks"]}
    if assessment["outcome"] != "PASSED" or checks["DECODABLE"]["actual"] != "FULL_AV_DECODE_COMPLETED":
        raise ValueError("The QC report lacks full decode evidence")
    path = directory / "result/rendered.mp4"
    result = probe(args.ffprobe, path)
    chapters = [(round(float(c["start_time"]) * 1000), c.get("tags", {}).get("title")) for c in result["chapters"]]
    report["chapters"] = chapters
    if sequence and chapters != list(zip([0] + [m["at_millis"] for m in markers], [c["original_asset_id"] for c in clips])):
        raise ValueError("The archived MP4 chapter starts or source IDs differ from the requested sequence")
    track = video_stream(result)
    seconds = float(track["duration"])
    report["output_video_duration_ms"] = round(seconds * 1000)
    report["output_video_frames_in_index"] = track.get("nb_frames")
    report["first_frame"] = frame_sample(args.ffmpeg, path, 0, True)
    report["last_frame"] = frame_sample(args.ffmpeg, path, max(0, seconds - 2), False)
    report["output_bytes"] = path.stat().st_size
    report["output_sha256"] = digest(path)
    if report["output_sha256"] != video_out["checksum"] or assessment["target_checksum"] != video_out["checksum"]:
        raise ValueError("The final MP4 differs from render or QC evidence")
    if [digest(p) for p in sources] != report["source_sha256"]:
        raise ValueError("Source bytes changed during acceptance")
    report["completed"] = True


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    which = parser.add_mutually_exclusive_group(required=True)
    which.add_argument("--source", action="append", type=Path, help="Read-only input. Repeat in cut order for a sequence.")
    which.add_argument("--source-list", type=Path, help="UTF-8 file with one source path per line in cut order; relative paths resolve from the list.")
    parser.add_argument("--test-destination", required=True, type=Path, help="Existing dedicated directory on the test disk.")
    parser.add_argument("--media", required=True, help="archive-media executable under test")
    parser.add_argument("--ffmpeg", default="ffmpeg")
    parser.add_argument("--ffprobe", default="ffprobe")
    args = parser.parse_args()
    if args.source_list:
        lines = args.source_list.read_text(encoding="utf-8-sig").splitlines()
        if not lines or any(not line for line in lines):
            parser.error("The source list must contain one path per line")
        args.source = [args.source_list.parent / line for line in lines]
    destination = args.test_destination.resolve(strict=True)
    for source in args.source:
        root = source.resolve(strict=True).parent
        if destination == root or root in destination.parents:
            parser.error("Test destination must be outside the source roots")
    directory = Path(tempfile.mkdtemp(prefix="long-render-", dir=destination))
    print(directory, flush=True)
    report = {"started_at": datetime.now(timezone.utc).isoformat(), "completed": False, "operations": {}, "control_queue_wait_seconds": None}
    try:
        verify(args, directory, report)
    finally:
        report["finished_at"] = datetime.now(timezone.utc).isoformat()
        write_json(directory / "acceptance.json", report)


if __name__ == "__main__":
    main()
