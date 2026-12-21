import sys
from collections.abc import AsyncGenerator

from hatchet_sdk import Context, Hatchet
from hatchet_sdk.exceptions import LifespanSetupError

hatchet = Hatchet()

LIFESPAN_SETUP_FAILURE_MESSAGE = "lifespan setup failed on purpose"
LIFESPAN_SETUP_FAILURE_EXIT_CODE = 17


@hatchet.task()
def lifespan_setup_failure_noop(input: None, ctx: Context) -> None:
    return None


async def failing_lifespan() -> AsyncGenerator[None, None]:
    raise RuntimeError(LIFESPAN_SETUP_FAILURE_MESSAGE)
    yield


def main() -> None:
    worker = hatchet.worker(
        "e2e-test-lifespan-setup-failure",
        workflows=[lifespan_setup_failure_noop],
        lifespan=failing_lifespan,
    )

    try:
        worker.start()
    except LifespanSetupError as e:
        if str(e.__cause__) == LIFESPAN_SETUP_FAILURE_MESSAGE:
            sys.exit(LIFESPAN_SETUP_FAILURE_EXIT_CODE)
        raise


if __name__ == "__main__":
    main()
