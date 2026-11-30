-- What blockbustr's own debrid accounts answered, per account per hour
-- (the Debrid page's provider usage): each lookup that reached an account
-- counts once under its outcome (served, not_cached, cached_elsewhere,
-- refused, failed). Links an addon resolved with its own keys never reach
-- these accounts and aren't counted. hour is the start of the UTC hour.

-- +goose Up
CREATE TABLE debrid_usage_hourly (
  provider text        NOT NULL,
  hour     timestamptz NOT NULL,
  outcome  text        NOT NULL,
  count    bigint      NOT NULL DEFAULT 0,
  PRIMARY KEY (provider, hour, outcome)
);

-- +goose Down
DROP TABLE debrid_usage_hourly;
