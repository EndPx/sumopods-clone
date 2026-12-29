ALTER TABLE ai_payment_orders ADD COLUMN provider_payment_id text CHECK (provider_payment_id <> '');
ALTER TABLE ai_payment_orders ADD UNIQUE (provider, merchant, environment, provider_payment_id);
