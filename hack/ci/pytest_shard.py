"""Partition pytest's own collection identically on every xdist worker."""

import os


def _schedule(items):
    # Negative webhooks observe a full 30s window. Eviction cases wait for
    # timers or worker restarts. Start those waits while other tests can run.
    waits, units, rest = [], [], []
    for item in items:
        if item.nodeid.startswith("examples/durable_eviction/") or (
            item.nodeid.startswith("examples/webhooks/")
            and ("_failure" in item.name or "_missing_" in item.name)
        ):
            waits.append(item)
        elif item.nodeid.startswith("tests/unit/"):
            units.append(item)
        else:
            rest.append(item)

    # xdist's load scheduler queues at least two items per worker even with
    # --maxschedchunk=1. Pair each long wait with a local unit test.
    for i, item in enumerate(waits):
        yield item
        if i < len(units):
            yield units[i]
    yield from rest
    yield from units[len(waits) :]


def pytest_collection_modifyitems(config, items):
    index = int(os.environ["SHARD_INDEX"])
    count = int(os.environ["SHARD_COUNT"])
    if not 0 <= index < count:
        raise ValueError(f"Invalid shard {index} of {count}")

    selected = items[index::count]
    deselected = [item for i, item in enumerate(items) if i % count != index]
    config.hook.pytest_deselected(items=deselected)
    items[:] = _schedule(selected)
