from pydantic import BaseModel

from hatchet_sdk import Context, Hatchet

hatchet = Hatchet()


class DynamicDagInput(BaseModel):
    name: str


class Output(BaseModel):
    message: str


# > Define standalone tasks
@hatchet.task(input_validator=DynamicDagInput)
async def dynamic_dag_greet(input: DynamicDagInput, ctx: Context) -> Output:
    return Output(message=f"Hello, {input.name}!")


@hatchet.task(input_validator=DynamicDagInput)
async def dynamic_dag_shout(input: DynamicDagInput, ctx: Context) -> Output:
    if ctx.was_skipped(dynamic_dag_greet):
        return Output(message=input.name.upper())

    return Output(message=ctx.task_output(dynamic_dag_greet).message.upper())


# !!


@hatchet.task(input_validator=DynamicDagInput)
async def dynamic_dag_skipped(input: DynamicDagInput, ctx: Context) -> Output:
    return Output(message="should be skipped")
