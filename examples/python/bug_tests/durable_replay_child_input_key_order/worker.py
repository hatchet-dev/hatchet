from hatchet_sdk import Context, DurableContext, Hatchet

hatchet = Hatchet()


@hatchet.task()
async def key_order_child_returns_dict(input: None, ctx: Context) -> dict[str, str]:
    # jsonb stores shorter keys first, so a replay reads this back as {"b": "2", "aaaa": "1"}
    return {"aaaa": "1", "b": "2"}


@hatchet.task(input_validator=dict[str, str])
async def key_order_child_echoes_input(
    input: dict[str, str], ctx: Context
) -> dict[str, str]:
    return input


@hatchet.durable_task()
async def durable_replay_child_input_key_order(
    input: None, ctx: DurableContext
) -> dict[str, list[str]]:
    first = await key_order_child_returns_dict.aio_run()
    second = await key_order_child_echoes_input.aio_run(first)

    return {"first_keys": list(first), "second_keys": list(second)}
