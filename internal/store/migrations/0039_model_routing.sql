-- weight: a backend's share inside its tier under the weighted strategy; 0 is fallback only.
ALTER TABLE model_deployments ADD COLUMN weight int NOT NULL DEFAULT 1 CHECK (weight BETWEEN 0 AND 1000);

-- How requests are spread over the backends sharing a model name, and what
-- happens when one fails. No row: the defaults (today's behaviour).
CREATE TABLE model_routing (
    model_name   text PRIMARY KEY,
    strategy     text NOT NULL DEFAULT 'cheapest' CHECK (strategy IN ('cheapest', 'weighted', 'least_busy', 'fastest')),
    failover     boolean NOT NULL DEFAULT true,
    max_attempts int CHECK (max_attempts > 0),
    updated_at   timestamptz NOT NULL DEFAULT now()
);
