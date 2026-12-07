-- 002_postage_hold.sql: Store two-phase svc-billing hold identifier for stranger postage escrow
ALTER TABLE nftmail_messages ADD COLUMN postage_hold_id VARCHAR(128) NOT NULL DEFAULT '';
