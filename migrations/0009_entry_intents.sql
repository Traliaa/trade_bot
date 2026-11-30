-- +goose Up
CREATE TABLE IF NOT EXISTS public.entry_intents (
    id uuid PRIMARY KEY,
    user_id bigint NOT NULL,
    account text NOT NULL,
    inst_id text NOT NULL,
    created_at timestamptz NOT NULL,
    plan jsonb NOT NULL,
    UNIQUE (user_id, account, inst_id)
);

-- +goose Down
-- Keep this table when rolling back an application image. Dropping it loses
-- evidence of orders whose submission has not yet been reconciled.
DROP TABLE public.entry_intents;
