DROP INDEX IF EXISTS public.idx_transfers_to_user;
DROP INDEX IF EXISTS public.idx_transfers_from_user;
DROP INDEX IF EXISTS public.uq_transfers_idem_key;
DROP TABLE IF EXISTS public.transfers;

DROP INDEX IF EXISTS public.uq_ledger_entries_transfer_side;
DROP INDEX IF EXISTS public.idx_ledger_entries_transfer;
DROP INDEX IF EXISTS public.idx_ledger_entries_user_time;
DROP TABLE IF EXISTS public.ledger_entries;

DROP INDEX IF EXISTS public.idx_wallets_currency_code;
DROP TABLE IF EXISTS public.wallets;

DROP TABLE IF EXISTS public.currencies;
