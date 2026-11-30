-- name: AddDebridUsage :exec
-- Counts one lookup's outcome on an account (hour: its start).
INSERT INTO debrid_usage_hourly (provider, hour, outcome, count) VALUES (@provider, @hour, @outcome, 1)
ON CONFLICT (provider, hour, outcome) DO UPDATE SET count = debrid_usage_hourly.count + 1;

-- name: DebridUsageSince :many
-- Each account's outcomes since a time.
SELECT provider, outcome, sum(count)::bigint AS count
FROM debrid_usage_hourly
WHERE hour >= @since
GROUP BY provider, outcome;

-- name: PruneDebridUsage :execrows
DELETE FROM debrid_usage_hourly WHERE hour < @before;
