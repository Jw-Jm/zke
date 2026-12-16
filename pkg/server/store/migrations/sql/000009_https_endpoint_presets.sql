-- The two seeded Agent endpoint presets predate the HTTPS-only decision, so
-- both still describe a plaintext enrollment URL. Rewrite only the exact seed
-- values: an operator who edited either row keeps their choice, and a row that
-- already serves HTTPS is left alone.
--
-- QUIC is untouched: it is a native TLS protocol, not an HTTP endpoint.
UPDATE agent_endpoint_profiles
SET registration_url = replace(registration_url, 'http://', 'https://'),
    revision = revision + 1,
    updated_by_user_id = NULL,
    updated_at = now()
WHERE id IN (
    '00000000-0000-0000-0000-000000000010',
    '00000000-0000-0000-0000-000000000011'
)
  AND registration_url IN (
    'http://127.0.0.1:8080',
    'http://host.docker.internal:8080'
  );
