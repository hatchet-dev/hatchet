from collections.abc import Generator
from subprocess import Popen

import pytest

from conftest import _on_demand_worker_fixture
from tests.lifespan_setup_failure.worker import LIFESPAN_SETUP_FAILURE_EXIT_CODE


@pytest.fixture
def on_demand_worker_without_health_check(
    request: pytest.FixtureRequest,
) -> Generator[Popen[bytes], None, None]:
    yield from _on_demand_worker_fixture(request, wait_for_health=False)


@pytest.mark.parametrize(
    "on_demand_worker_without_health_check",
    [["poetry", "run", "python", "tests/lifespan_setup_failure/worker.py"]],
    indirect=True,
)
def test_worker_exits_nonzero_when_lifespan_setup_fails(
    on_demand_worker_without_health_check: Popen[bytes],
) -> None:
    assert (
        on_demand_worker_without_health_check.wait(timeout=30)
        == LIFESPAN_SETUP_FAILURE_EXIT_CODE
    )
