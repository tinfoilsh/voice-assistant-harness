"""Writes the detector's weights and its test reference from Silero VAD's ONNX file.

    python weights.py <silero_vad.onnx> <clip.s16le>

The ONNX file is `src/silero_vad/data/silero_vad.onnx` of snakers4/silero-vad
at tag v6.3 (SHA-256 f6f4407b41e05e277e7f5cfd9b9ae957b1dfe763c6076a934734c0b448e09b31).
Needs numpy, onnx and onnxruntime. The weights are the tensors of the model's
16 kHz branch as little-endian float32, in the order vad.go reads them. The
reference is what onnxruntime answers for each 512-sample window of the clip,
which must be mono 16-bit PCM at 16 kHz.
"""
import json
import sys
from pathlib import Path

import numpy as np
import onnx
import onnxruntime
from onnx import numpy_helper

TENSORS = [
    ("stft.forward_basis_buffer", (258, 1, 256)),
    ("encoder.0.reparam_conv.weight", (128, 129, 3)),
    ("encoder.0.reparam_conv.bias", (128,)),
    ("encoder.1.reparam_conv.weight", (64, 128, 3)),
    ("encoder.1.reparam_conv.bias", (64,)),
    ("encoder.2.reparam_conv.weight", (64, 64, 3)),
    ("encoder.2.reparam_conv.bias", (64,)),
    ("encoder.3.reparam_conv.weight", (128, 64, 3)),
    ("encoder.3.reparam_conv.bias", (128,)),
    ("decoder.rnn.weight_ih", (512, 128)),
    ("decoder.rnn.weight_hh", (512, 128)),
    ("decoder.rnn.bias_ih", (512,)),
    ("decoder.rnn.bias_hh", (512,)),
    ("decoder.decoder.2.weight", (1, 128, 1)),
    ("decoder.decoder.2.bias", (1,)),
]
WINDOW, CONTEXT, RATE = 512, 64, 16000


def weights(model: Path) -> bytes:
    branch = next(a.g for n in onnx.load(model).graph.node if n.op_type == "If" for a in n.attribute if a.name == "then_branch")
    found = {t.name: numpy_helper.to_array(t) for t in branch.initializer}
    out = b""
    for name, shape in TENSORS:
        tensor = found["16k/" + name]
        assert tensor.shape == shape and tensor.dtype == np.float32, (name, tensor.shape, tensor.dtype)
        out += tensor.astype("<f4").tobytes()
    return out


def reference(model: Path, clip: Path) -> list[float]:
    options = onnxruntime.SessionOptions()
    options.intra_op_num_threads = options.inter_op_num_threads = 1
    session = onnxruntime.InferenceSession(model, sess_options=options, providers=["CPUExecutionProvider"])
    samples = np.frombuffer(clip.read_bytes(), dtype="<i2").astype(np.float32) / 32768
    state, context, answers = np.zeros((2, 1, 128), np.float32), np.zeros(CONTEXT, np.float32), []
    for start in range(0, len(samples) - WINDOW + 1, WINDOW):
        window = np.concatenate([context, samples[start:start + WINDOW]])
        output, state = session.run(None, {"input": window[None, :], "state": state, "sr": np.array(RATE, np.int64)})
        context = window[-CONTEXT:]
        answers.append(float(output[0, 0]))
    return answers


if __name__ == "__main__":
    model, clip = Path(sys.argv[1]), Path(sys.argv[2])
    here = Path(__file__).parent
    (here / "silero_vad_16k.f32").write_bytes(weights(model))
    (here / "testdata").mkdir(exist_ok=True)
    (here / "testdata" / "speech.s16le").write_bytes(clip.read_bytes())
    (here / "testdata" / "reference.json").write_text(json.dumps(reference(model, clip)) + "\n")
