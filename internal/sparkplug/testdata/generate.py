"""Regenerates the *.bin payloads of this directory with an external library.

    pip install pysparkplug==0.6.1
    python internal/sparkplug/testdata/generate.py

pysparkplug serializes with the protobuf classes generated from the
sparkplug_b.proto of Eclipse Tahu, so these files check the decoder against
the real field numbers and not against our own reading of them. The expected
values are in decode_external_test.go.
"""

import math
from pathlib import Path

from pysparkplug import DataType, DBirth, Metric, NBirth, NData

HERE = Path(__file__).parent
TS = 1700000000000


def metric(name, datatype, value, **extra):
    return Metric(timestamp=TS + 1, name=name, datatype=datatype, value=value, **extra)


nbirth = NBirth(
    timestamp=TS,
    seq=7,
    metrics=(
        metric("bdSeq", DataType.INT64, 3),
        metric("Node Control/Rebirth", DataType.BOOLEAN, False),
        metric("int8", DataType.INT8, -8),
        metric("int16", DataType.INT16, -1600),
        metric("int32", DataType.INT32, -320000),
        metric("int64", DataType.INT64, -6400000000),
        metric("uint8", DataType.UINT8, 200),
        metric("uint16", DataType.UINT16, 60000),
        metric("uint32", DataType.UINT32, 4000000000),
        metric("uint64", DataType.UINT64, 9000000000),
        metric("float", DataType.FLOAT, 21.5, alias=12),
        metric("double", DataType.DOUBLE, 2.718281828),
        metric("string", DataType.STRING, "línea 1"),
        metric("text", DataType.TEXT, "running"),
        metric("bytes", DataType.BYTES, b"\x00\x01\xff"),
        metric("null", DataType.INT32, None, is_null=True),
    ),
)
(HERE / "nbirth.bin").write_bytes(nbirth.encode())

# DATA messages carry the alias instead of the name, and no datatype.
ndata = NData(
    timestamp=TS + 1000,
    seq=8,
    metrics=(Metric(timestamp=TS + 1001, name=None, alias=12, datatype=DataType.FLOAT, value=22.25),),
)
(HERE / "ndata_alias.bin").write_bytes(ndata.encode())

dbirth = DBirth(
    timestamp=TS,
    seq=1,
    metrics=(
        metric("nan", DataType.FLOAT, math.nan),
        metric("inf", DataType.DOUBLE, math.inf),
    ),
)
(HERE / "dbirth_non_finite.bin").write_bytes(dbirth.encode())
