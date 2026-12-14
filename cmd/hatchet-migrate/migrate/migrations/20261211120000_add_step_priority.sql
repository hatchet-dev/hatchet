-- +goose Up
-- +goose StatementBegin
ALTER TABLE "Step" ADD COLUMN "priority" INTEGER;
ALTER TABLE v1_task ADD COLUMN child_task_priority INTEGER;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE v1_task DROP COLUMN child_task_priority;
ALTER TABLE "Step" DROP COLUMN "priority";
-- +goose StatementEnd
