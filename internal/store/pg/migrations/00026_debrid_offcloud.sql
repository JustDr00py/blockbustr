-- Offcloud joins Real-Debrid and TorBox as a debrid account provider.

-- +goose Up
ALTER TABLE debrid_accounts DROP CONSTRAINT debrid_accounts_provider_check;
ALTER TABLE debrid_accounts ADD CONSTRAINT debrid_accounts_provider_check
    CHECK (provider IN ('realdebrid', 'torbox', 'offcloud'));

-- +goose Down
DELETE FROM debrid_accounts WHERE provider = 'offcloud';
ALTER TABLE debrid_accounts DROP CONSTRAINT debrid_accounts_provider_check;
ALTER TABLE debrid_accounts ADD CONSTRAINT debrid_accounts_provider_check
    CHECK (provider IN ('realdebrid', 'torbox'));
