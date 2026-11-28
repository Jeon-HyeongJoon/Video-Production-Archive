"""Classify a pipe of interleaved 16 kHz float32 PCM, emitting one JSON record."""

import hashlib
import io
import json
import sys
import zipfile
from collections import deque
from dataclasses import dataclass
from itertools import chain

try:
    import numpy as np
    from ai_edge_litert.interpreter import Interpreter
except (ImportError, OSError):
    sys.exit(10)


WINDOW = 15600
MODEL_BYTES = 4126810
SPEECH = ("Speech", "Child speech, kid speaking", "Conversation",
          "Narration, monologue", "Speech synthesizer", "Whispering")
SINGING = ("Singing", "Choir", "Yodeling", "Chant", "Mantra", "Child singing",
           "Synthetic singing", "Rapping", "Humming")
CROWD = ("Crowd", "Cheering", "Applause", "Clapping", "Chatter",
         "Hubbub, speech noise, speech babble")


def load_model(path, expected_digest):
    # Load exactly the bytes verified here, including Google's attached labels.
    try:
        with open(path, "rb") as model:
            contents = model.read(MODEL_BYTES + 1)
        if hashlib.sha256(contents).hexdigest() != expected_digest:
            sys.exit(11)
    except OSError:
        sys.exit(11)
    with zipfile.ZipFile(io.BytesIO(contents)) as archive:
        labels = archive.read("yamnet_label_list.txt").decode("utf-8").splitlines()
    music = labels[labels.index("Music"):labels.index("Scary music") + 1]
    groups = [np.array([labels.index(label) for label in group])
              for group in (SPEECH, music, SINGING, CROWD, ["Silence"])]
    model = Interpreter(model_content=contents, num_threads=1)
    model.allocate_tensors()
    source, = model.get_input_details()
    target, = model.get_output_details()
    if (tuple(source["shape"]) != (WINDOW,) or source["dtype"] != np.float32
            or tuple(target["shape"]) != (1, len(labels)) or len(labels) != 521):
        raise ValueError("unexpected model tensors")
    return model, source["index"], target["index"], groups


@dataclass
class Window:
    size: int
    eligible: bool = False
    sustained: bool = False
    anchor: bool = False
    music: bool = False
    crowd: bool = False
    silence: bool = False
    uncertain: bool = False


def classify(pcm, size, model, source, target, groups):
    # Each category may be present in the same window. Count each interval once
    # per category even if multiple channels or labels support it.
    result = Window(size)
    waveform = np.zeros(WINDOW, dtype=np.float32)
    for channel in pcm.T:
        waveform[:len(channel)] = channel
        peak = float(np.max(np.abs(channel)))
        # A bounded gain accommodates a quiet microphone without boosting
        # near-zero PCM to full scale. It affects only classifier input.
        if 0.001 < peak < 0.15:
            waveform *= min(12.0, 0.15 / peak)
        model.set_tensor(source, waveform)
        model.invoke()
        scores = model.get_tensor(target)[0]
        if not np.all(np.isfinite(scores)) or np.min(scores) < 0 or np.max(scores) > 1:
            raise ValueError("invalid model scores")
        voice, instruments, singing, people, quiet = (float(scores[group].max()) for group in groups)
        song = max(instruments, singing)
        distinct_voice = voice >= max(singing, people) + 0.15 and voice >= instruments * 0.75
        result.eligible |= distinct_voice and voice >= 0.35
        result.sustained |= distinct_voice and voice >= 0.70 and size == WINDOW
        result.anchor |= distinct_voice and voice >= 0.80 and size == WINDOW
        result.music |= song >= 0.35
        result.crowd |= people >= 0.20
        result.silence |= quiet >= 0.5 or peak == 0
        # Short padded tails have little audio for inference. Retain weak voice
        # evidence and unexplained audio for review, including on one channel.
        if peak > 0 and (voice >= 0.10 or max(song, people) < 0.35 and quiet < 0.5
                         or len(channel) < 1600):
            result.uncertain = True
    return result


def windows_from_pcm(channels, model):
    previous = None
    while raw := sys.stdin.buffer.read(WINDOW * channels * 4):
        pcm = np.frombuffer(raw, dtype="<f4").reshape(-1, channels)
        if not np.isfinite(pcm).all():
            raise ValueError("invalid PCM")
        size = len(pcm)
        # Give a short final block real left context when available. Credit
        # only its newly read samples, so durations never exceed the track.
        if size < WINDOW and previous is not None:
            pcm = np.concatenate((previous[size:], pcm))
        yield classify(pcm, size, *model)
        previous = pcm


def confirmed_pair(left, right):
    return (left is not None and right is not None and left.sustained
            and right.sustained and (left.anchor or right.anchor))


def main():
    model_path, digest, channels_arg, range_limit_arg = sys.argv[1:]
    model = load_model(model_path, digest)
    range_limit = int(range_limit_arg)
    frames = windows = speech = music = crowd = silence = uncertain = 0
    first_speech = -1
    ranges = []
    range_overflow = False
    nearby = deque([None, None], maxlen=5)
    for window in chain(windows_from_pcm(int(channels_arg), model), [None, None]):
        nearby.append(window)
        if len(nearby) < 5:
            continue
        current = nearby[2]
        # A pair of strong adjacent windows supports that passage and at most
        # one adjoining eligible window on either side. Isolated peaks stay
        # uncertain even on files that contain confirmed speech elsewhere.
        voice = current.eligible and any(confirmed_pair(nearby[i], nearby[i + 1]) for i in range(4))
        size = current.size
        if voice and first_speech == -1:
            first_speech = frames
        if voice and not range_overflow:
            if ranges and ranges[-1][1] == frames:
                ranges[-1][1] += size
            elif len(ranges) < range_limit:
                ranges.append([frames, frames + size])
            else:
                ranges.clear()
                range_overflow = True
        speech += size if voice else 0
        music += size if current.music else 0
        crowd += size if current.crowd else 0
        silence += size if current.silence else 0
        uncertain += size if current.uncertain and not voice else 0
        windows += 1
        frames += size
    print(json.dumps(dict(model_sha256=digest, frames=frames, windows=windows,
                          speech=speech, music=music, crowd=crowd, silence=silence,
                          uncertain=uncertain, first_speech=first_speech,
                          ranges=ranges, range_overflow=range_overflow)))


if __name__ == "__main__":
    main()
