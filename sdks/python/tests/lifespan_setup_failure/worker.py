from collections.abc import AsyncGenerator

from hatchet_sdk import Context, Hatchet

hatchet = Hatchet()


@hatchet.task()
def lifespan_setup_failure_noop(input: None, ctx: Context) -> None:
    return None


async def failing_lifespan() -> AsyncGenerator[None, None]:
    raise RuntimeError("lifespan setup failed on purpose")
    yield


def main() -> None:
    worker = hatchet.worker(
        "e2e-test-lifespan-setup-failure",
        workflows=[lifespan_setup_failure_noop],
        lifespan=failing_lifespan,
    )

    worker.start()


if __name__ == "__main__":
    main()
