-- +goose Up
CREATE TABLE upgrade_probe (id INTEGER);

-- +goose Down
DROP TABLE upgrade_probe;
