"""Prepare a worker's offline speech runtime and optional acceptance recordings."""

import argparse
import hashlib
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import urllib.request
import venv


MODEL = ("yamnet.tflite",
         "https://storage.googleapis.com/mediapipe-models/audio_classifier/yamnet/float32/1/yamnet.tflite",
         "4d8b4a53282dc83ef04e3e7dbc4fbc98082e34e44ed798e16c3a0cdd4c584faf")
RECORDINGS = (
    ("jfk.wav", "https://raw.githubusercontent.com/ggml-org/whisper.cpp/v1.8.2/samples/jfk.wav",
     "59dfb9a4acb36fe2a2affc14bacbee2920ff435cb13cc314a08c13f66ba7860e"),
    ("fishin.ogg", "https://librosa.org/data/audio/Karissa_Hobbs_-_Lets_Go_Fishin.ogg",
     "27b3667c396c1831511aa3c415fcf582b6e8be560cafb844c5b67b76b72c1cb3"),
    ("nutcracker.ogg",
     "https://librosa.org/data/audio/Kevin_MacLeod_-_P_I_Tchaikovsky_Dance_of_the_Sugar_Plum_Fairy.ogg",
     "b5c1a3e26310e6618d3c124f458654cd235650fcb9db7d711302644566600484"),
    ("clapping.wav", "https://raw.githubusercontent.com/karolpiczak/ESC-50/33c8ce9eb2cf0b1c2f8bcf322eb349b6be34dbb6/audio/1-104089-A-22.wav",
     "2b6ec14aafc6ed98c833c5c7e56780d283f3ceaea0d4c3c142b2f49fcc2fd215"),
)


def download(directory, artifact):
    name, url, digest = artifact
    dest = directory / name
    if dest.is_file():
        with dest.open("rb") as stream:
            if hashlib.file_digest(stream, "sha256").hexdigest() == digest:
                return
    tmp = tempfile.NamedTemporaryFile(dir=directory, delete=False)
    try:
        checksum = hashlib.sha256()
        with tmp, urllib.request.urlopen(url, timeout=60) as response:
            while block := response.read(128 * 1024):
                checksum.update(block)
                tmp.write(block)
        if checksum.hexdigest() != digest:
            raise ValueError(f"SHA-256 mismatch for {name}")
        os.replace(tmp.name, dest)
    finally:
        Path(tmp.name).unlink(missing_ok=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("directory", type=Path)
    parser.add_argument("--with-acceptance-audio", action="store_true")
    args = parser.parse_args()
    if sys.version_info[:2] not in ((3, 11), (3, 12)):
        parser.error("run this installer with 64-bit CPython 3.11 or 3.12")
    directory = args.directory.resolve()
    directory.mkdir(parents=True, exist_ok=True)
    environment = directory / "venv"
    python = environment / ("Scripts/python.exe" if os.name == "nt" else "bin/python")
    if not python.is_file():
        venv.EnvBuilder(with_pip=True).create(environment)
    subprocess.run([python, "-I", "-m", "pip", "install", "--only-binary=:all:",
                    "-r", Path(__file__).with_name("requirements.txt")], check=True)
    download(directory, MODEL)
    if args.with_acceptance_audio:
        for recording in RECORDINGS:
            download(directory, recording)
    subprocess.run([python, "-I", "-c",
                    "from ai_edge_litert.interpreter import Interpreter; import sys; "
                    "Interpreter(model_path=sys.argv[1], num_threads=1).allocate_tensors()",
                    directory / MODEL[0]], check=True)
    print(f"ARCHIVE_SPEECH_PYTHON={python}")
    print(f"ARCHIVE_SPEECH_MODEL={directory / MODEL[0]}")


if __name__ == "__main__":
    main()
