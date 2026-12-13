-- +goose Up
-- Tenancy S5: a suspension or a reinstatement by the operator carries a note saying why. The history is
-- append-only already; this only gives it somewhere to put the words. A note is for the console; the
-- clinic's own role can read none of this table.
ALTER TABLE tenancy.status_history ADD COLUMN note text CHECK (note IS NULL OR (btrim(note) <> '' AND char_length(note) <= 500));

-- +goose Down
ALTER TABLE tenancy.status_history DROP COLUMN note;
