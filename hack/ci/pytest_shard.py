"""Partition pytest's own collection identically on every xdist worker."""

import os


def pytest_collection_modifyitems(config, items):
    index = int(os.environ["SHARD_INDEX"])
    count = int(os.environ["SHARD_COUNT"])
    if not 0 <= index < count:
        raise ValueError(f"Invalid shard {index} of {count}")

    selected = items[index::count]
    deselected = [item for i, item in enumerate(items) if i % count != index]
    config.hook.pytest_deselected(items=deselected)
    items[:] = selected
