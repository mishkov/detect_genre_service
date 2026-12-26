#!/usr/bin/env python3
"""One warmed Essentia model worker. Stdin and the original stdout carry JSONL."""

import json
import os
from pathlib import Path
import sys
import traceback
import wave


def main():
    # Native libraries can print to stdout during import and graph loading.
    # Give the JSON protocol its own stream before importing any of them.
    with os.fdopen(os.dup(sys.stdout.fileno()), "w", encoding="utf-8") as protocol:
        os.dup2(sys.stderr.fileno(), sys.stdout.fileno())
        os.environ.setdefault("TF_CPP_MIN_LOG_LEVEL", "2")
        os.environ.setdefault("TF_NUM_INTEROP_THREADS", "1")
        os.environ.setdefault("TF_NUM_INTRAOP_THREADS", "1")
        os.environ.setdefault("OMP_NUM_THREADS", "1")

        try:
            serve(protocol)
        except Exception as error:
            # Report the exception type and source location across the private pipe.
            # Exception messages and locals can contain file paths or audio data.
            frames = traceback.extract_tb(error.__traceback__, limit=-16)
            send(protocol, {"failure": {
                "type": type(error).__name__,
                "frames": [
                    {"file": Path(frame.filename).name, "function": frame.name, "line": frame.lineno}
                    for frame in frames
                ],
            }})
            raise


def serve(protocol):
    model_dir = Path(sys.argv[1])
    max_seconds = int(sys.argv[2])
    model = DiscogsModel(model_dir)
    send(protocol, {"ready": True})

    for line in sys.stdin:
        path = json.loads(line)["path"]
        with wave.open(path, "rb") as wav:
            frames, rate = wav.getnframes(), wav.getframerate()
        if frames > rate * max_seconds:
            send(protocol, {"error": "audio_too_long"})
        elif frames * 10 < rate * 21:
            send(protocol, {"error": "audio_too_short"})
        else:
            send(protocol, {"genres": model.predict(path)})


def send(protocol, value):
    print(json.dumps(value, separators=(",", ":"), allow_nan=False), file=protocol, flush=True)


class DiscogsModel:
    def __init__(self, directory):
        import essentia
        import numpy as np
        from essentia.standard import MonoLoader, TensorflowPredict2D, TensorflowPredictEffnetDiscogs

        # Essentia's scheduler emits routine reset warnings during inference.
        # Exceptions still propagate to stderr and terminate the worker.
        essentia.log.warningActive = False
        self.np = np
        self.mono_loader = MonoLoader
        head = "genre_discogs400-discogs-effnet-1"
        with (directory / (head + ".json")).open(encoding="utf-8") as file:
            metadata = json.load(file)
        self.labels = metadata["classes"]
        if (
            metadata["version"] != "1"
            or len(self.labels) != 400
            or len(set(self.labels)) != 400
            or any(not isinstance(label, str) or "---" not in label for label in self.labels)
        ):
            raise ValueError("Expected the Genre Discogs400 v1 metadata with 400 unique style labels")

        self.embedding = TensorflowPredictEffnetDiscogs(
            graphFilename=str(directory / "discogs-effnet-bs64-1.pb"),
            output="PartitionedCall:1",
        )
        self.classifier = TensorflowPredict2D(
            graphFilename=str(directory / (head + ".pb")),
            input="serving_default_model_Placeholder",
            output="PartitionedCall:0",
        )
        self.scores(np.zeros(3 * 16000, dtype=np.float32))

    def scores(self, samples):
        predictions = self.classifier(self.embedding(samples))
        if (
            predictions.ndim != 2
            or predictions.shape[0] == 0
            or predictions.shape[1] != len(self.labels)
            or not self.np.isfinite(predictions).all()
            or (predictions < 0).any()
            or (predictions > 1).any()
        ):
            raise ValueError("Expected finite Discogs400 scores in [0, 1] for every audio patch")
        return predictions.mean(axis=0, dtype=self.np.float64)

    def predict(self, path):
        samples = self.mono_loader(filename=path, sampleRate=16000, resampleQuality=4)()
        scores = self.scores(samples)
        ranked = sorted(range(len(scores)), key=lambda index: -scores[index])
        return [{"label": self.labels[index], "score": float(scores[index])} for index in ranked]


if __name__ == "__main__":
    main()
