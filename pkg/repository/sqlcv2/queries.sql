-- Queries of the v2 engine. None yet: the schema in sql/schema/v2.sql is under review, and the
-- query files are added together with the code that uses them.
--
-- sqlc refuses to generate from a directory with no queries, so this one placeholder keeps the
-- row types (models.go) and the Queries receiver (db.go) generated from the schema. It is not
-- used by the engine and goes away with the first real query file.

-- name: V2SchemaPlaceholder :one
SELECT 1::integer AS placeholder;
