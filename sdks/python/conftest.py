import os
from collections.abc import AsyncGenerator, Generator
from subprocess import Popen
from typing import cast
from uuid import uuid4

import pytest
import pytest_asyncio

from hatchet_sdk import DesiredWorkerLabel, Hatchet
from hatchet_sdk.engine_version import MinEngineVersion, semver_less_than
from tests.worker_fixture import get_free_port, hatchet_worker


@pytest_asyncio.fixture(scope="session", loop_scope="session")
async def hatchet() -> AsyncGenerator[Hatchet, None]:
    yield Hatchet()


@pytest.fixture
def test_run_id() -> str:
    return str(uuid4())


@pytest_asyncio.fixture(scope="session", loop_scope="session")
async def engine_version(hatchet: Hatchet) -> str | None:
    return await hatchet.aio_get_engine_version()


@pytest_asyncio.fixture(scope="session", loop_scope="session")
async def supports_observability(engine_version: str | None) -> bool:
    if not engine_version:
        return False
    return not semver_less_than(engine_version, MinEngineVersion.OBSERVABILITY)


@pytest.fixture
def _skip_unless_observability(supports_observability: bool) -> None:
    if not supports_observability:
        pytest.skip(
            f"Engine does not support observability (requires >= {MinEngineVersion.OBSERVABILITY})"
        )


@pytest_asyncio.fixture(scope="session", loop_scope="session")
async def supports_batching(engine_version: str | None) -> bool:
    if not engine_version:
        return False
    return not semver_less_than(engine_version, MinEngineVersion.BATCHING)


@pytest.fixture
def _skip_unless_batching(supports_batching: bool) -> None:
    if not supports_batching:
        pytest.skip(
            f"Engine does not support batch tasks (requires >= {MinEngineVersion.BATCHING})"
        )


@pytest.fixture(scope="session", autouse=True)
def worker() -> Generator[Popen[bytes], None, None]:
    command = ["poetry", "run", "python", "examples/worker.py"]

    with hatchet_worker(command, get_free_port()) as proc:
        yield proc


@pytest.fixture(scope="session")
def own_worker_label() -> DesiredWorkerLabel:
    """
    Keeps a run on the worker started by this pytest process. Each xdist process
    stops its worker when it runs out of tests, which evicts and replays any
    durable run waiting on that worker, including runs from other processes.
    """
    return DesiredWorkerLabel(
        key="pytest-process",
        value=os.getenv("PYTEST_XDIST_WORKER", "main"),
        required=True,
    )


def _on_demand_worker_fixture(
    request: pytest.FixtureRequest,
    wait_for_health: bool = True,
) -> Generator[Popen[bytes], None, None]:
    command = cast("list[str]", request.param)

    with hatchet_worker(command, get_free_port(), wait_for_health) as proc:
        yield proc


@pytest.fixture
def on_demand_worker(
    request: pytest.FixtureRequest,
) -> Generator[Popen[bytes], None, None]:
    yield from _on_demand_worker_fixture(request)
