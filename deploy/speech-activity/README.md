# Offline speech assessment

Prepare the Worker with a 64-bit CPython 3.11 or 3.12 installation, FFmpeg and the Google YAMNet model. Setup downloads the packages and model once. The running Worker decodes local media and performs CPU inference offline with one LiteRT thread.

## Windows

Run from the repository root in PowerShell. Choose an installation directory readable by the Worker service account.

```powershell
py -3.12 deploy/speech-activity/install.py C:/Archive/tools/speech-activity
$env:ARCHIVE_SPEECH_PYTHON = 'C:/Archive/tools/speech-activity/venv/Scripts/python.exe'
$env:ARCHIVE_SPEECH_MODEL = 'C:/Archive/tools/speech-activity/yamnet.tflite'
```

Set the same two values in the service environment and restart the Worker. The Worker uses its configured FFmpeg executable. For an intake caller without an explicit executable, set `ARCHIVE_SPEECH_FFMPEG` or place FFmpeg beside ffprobe.

## macOS and Linux

```sh
python3.12 deploy/speech-activity/install.py "$HOME/archive-tools/speech-activity"
export ARCHIVE_SPEECH_PYTHON="$HOME/archive-tools/speech-activity/venv/bin/python"
export ARCHIVE_SPEECH_MODEL="$HOME/archive-tools/speech-activity/yamnet.tflite"
```

The installer verifies the version 1 float32 model against SHA-256 `4d8b4a53282dc83ef04e3e7dbc4fbc98082e34e44ed798e16c3a0cdd4c584faf`. Every analysis verifies the exact bytes used for inference. The model includes its 521 labels. [Google Audio Classifier](https://ai.google.dev/edge/mediapipe/solutions/audio/audio_classifier) · [Versioned model download](https://storage.googleapis.com/mediapipe-models/audio_classifier/yamnet/float32/1/yamnet.tflite) · [LiteRT runtime wheels](https://pypi.org/project/ai-edge-litert/2.1.3/)

## Decision evidence

`yamnet-tflite-cpu@v1` evaluates contiguous 975 ms windows of 16 kHz audio through EOF. It uses real left context for a short final window and counts only its newly read samples. Label evidence for spoken voice, music including singing, and crowd can overlap. A bounded gain on quiet windows precedes inference. Two adjacent full windows with strong speech evidence and a margin over competing vocal or crowd labels establish a speech passage. One eligible window on either side can join it. FFmpeg aligns the selected stream to the media presentation clock before analysis, including leading silence when its first packet is delayed. The resulting intervals have window-level timing.

The adapter evaluates the FFmpeg mono downmix of each track and selects the track with the most confirmed speech. For multichannel audio it also checks each channel for passages that disappear in the downmix. Such passages require review. A negative decision requires complete decoded coverage and recognizable non-speech evidence on every track. The allowed difference from the inspected duration is 1 percent, up to 50 ms. Weak or isolated voice evidence, incomplete decoding, a missing runtime and overflow beyond 512 disjoint speech intervals require review. Brief utterances and crowd conversation can require review. The reported durations describe classifier windows.

## Real adapter acceptance

Rerun the installer with `--with-acceptance-audio` to download digest-pinned test recordings alongside the model. Set `ARCHIVE_SPEECH_ACCEPTANCE=1`, the two service variables above, and `ARCHIVE_FFMPEG_PATH` to the FFmpeg executable. Run from the repository root.

```sh
go test -count=1 -v ./internal/adapter/speechactivity -run '^TestOfflineSpeechAssessment$'
```

The fixtures include the JFK speech excerpt from whisper.cpp, *Let's Go Fishin’* by Karissa Hobbs, *Dance of the Sugar Plum Fairy* by Kevin MacLeod and an ESC-50 excerpt of *Clapping Small Room* by sorohanro. The music recordings are CC BY 3.0. ESC-50 distributes the dataset under CC BY-NC 3.0 and lists the original clapping recording as CC BY. Only the optional test setup downloads these recordings. [whisper.cpp recording](https://github.com/ggml-org/whisper.cpp/blob/v1.8.2/samples/jfk.wav) · [Karissa Hobbs recording credit](https://librosa.org/data/audio/Karissa_Hobbs_-_Lets_Go_Fishin.txt) · [Kevin MacLeod recording credit](https://librosa.org/data/audio/Kevin_MacLeod_-_P_I_Tchaikovsky_Dance_of_the_Sugar_Plum_Fairy.txt) · [ESC-50 attribution](https://github.com/karolpiczak/ESC-50/blob/33c8ce9eb2cf0b1c2f8bcf322eb349b6be34dbb6/LICENSE)
