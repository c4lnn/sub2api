-- Keep observed OpenAI service tiers separate from the billing tier.
ALTER TABLE usage_logs
    ADD COLUMN IF NOT EXISTS outbound_service_tier TEXT,
    ADD COLUMN IF NOT EXISTS upstream_response_service_tier TEXT;
