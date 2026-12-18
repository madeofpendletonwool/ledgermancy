-- +goose Up
-- NO_ACCOUNTS items become reconnectable.
--
-- The syncer used to record Plaid's ITEM_ERROR/NO_ACCOUNTS as a generic 'error'
-- carrying the whole error string. The Accounts page offers Reconnect only for
-- login_required, and the sync sweep skips non-active items, so such an item sat
-- stuck with no way back but unlinking it — losing its history. The syncer now
-- records it as login_required / NO_ACCOUNTS; this brings existing items in line.
UPDATE plaid_items
   SET status = 'login_required', error_code = 'NO_ACCOUNTS'
 WHERE status = 'error'
   AND error_code LIKE '%NO_ACCOUNTS%';

-- +goose Down
UPDATE plaid_items
   SET status = 'error'
 WHERE status = 'login_required'
   AND error_code = 'NO_ACCOUNTS';
