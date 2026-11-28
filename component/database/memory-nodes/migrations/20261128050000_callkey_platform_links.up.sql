-- This is an authentication grant shared by the identity node and the calls
-- service. Exactly one live grant can authorize a given site/owner/key.
CREATE TABLE IF NOT EXISTS identity_callkey_links (
    link_id text PRIMARY KEY,
    user_id text NOT NULL,
    site_id text NOT NULL,
    site_owner_id text NOT NULL,
    origin text NOT NULL,
    key_id text NOT NULL,
    key_label text NOT NULL,
    UNIQUE (site_id, site_owner_id, key_id)
);
CREATE INDEX IF NOT EXISTS identity_callkey_links_actor_idx ON identity_callkey_links (user_id, origin, key_id);
