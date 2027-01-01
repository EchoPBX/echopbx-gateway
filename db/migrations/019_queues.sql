-- Call queues: callers wait in a queue and are offered to the members who are
-- joined and not paused. A queue has allowed extensions (queue_members), and
-- each waiting caller is a turn (queue_turns) that survives a restart.
-- Apply once after 018, as echopbx_migrator or a superuser:
-- psql -v ON_ERROR_STOP=1 -f 019_queues.sql
BEGIN;

CREATE TABLE public.queues (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL REFERENCES public.tenants (id) ON DELETE CASCADE,
    -- key names the queue's extensions in Asterisk.
    key INTEGER GENERATED ALWAYS AS IDENTITY UNIQUE,
    name TEXT NOT NULL,
    number TEXT NOT NULL,
    strategy TEXT NOT NULL DEFAULT 'ringall',
    ring_seconds INTEGER NOT NULL DEFAULT 20,
    retry_seconds INTEGER NOT NULL DEFAULT 5,
    wrapup_seconds INTEGER NOT NULL DEFAULT 10,
    -- 0 means no limit.
    max_callers INTEGER NOT NULL DEFAULT 0,
    -- 0 means off: members are not paused after missed calls.
    autopause_after INTEGER NOT NULL DEFAULT 0,
    music TEXT NOT NULL DEFAULT 'default',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT queues_tenant_name_unique UNIQUE (tenant_id, name),
    CONSTRAINT queues_tenant_number_unique UNIQUE (tenant_id, number),
    CONSTRAINT queues_tenant_id_unique UNIQUE (tenant_id, id),
    CONSTRAINT queues_name_length CHECK (char_length(name) BETWEEN 1 AND 80),
    CONSTRAINT queues_number_format CHECK (number ~ '^[0-9]{2,12}$'),
    CONSTRAINT queues_strategy_check CHECK (strategy IN ('ringall', 'longestidle', 'roundrobin', 'inorder')),
    CONSTRAINT queues_ring_check CHECK (ring_seconds BETWEEN 5 AND 120),
    CONSTRAINT queues_retry_check CHECK (retry_seconds BETWEEN 0 AND 60),
    CONSTRAINT queues_wrapup_check CHECK (wrapup_seconds BETWEEN 0 AND 600),
    CONSTRAINT queues_max_callers_check CHECK (max_callers BETWEEN 0 AND 1000),
    CONSTRAINT queues_autopause_check CHECK (autopause_after BETWEEN 0 AND 20)
);

-- A row exists only for an extension allowed in the queue. The composite key
-- ties both sides to the same tenant, so another tenant's extension is refused.
CREATE TABLE public.queue_members (
    tenant_id UUID NOT NULL,
    queue_id UUID NOT NULL,
    extension_id UUID NOT NULL,
    joined BOOLEAN NOT NULL DEFAULT FALSE,
    paused BOOLEAN NOT NULL DEFAULT FALSE,
    missed INTEGER NOT NULL DEFAULT 0,
    last_call_at TIMESTAMPTZ,
    PRIMARY KEY (queue_id, extension_id),
    CONSTRAINT queue_members_queue_fkey
        FOREIGN KEY (tenant_id, queue_id) REFERENCES public.queues (tenant_id, id) ON DELETE CASCADE,
    CONSTRAINT queue_members_extension_fkey
        FOREIGN KEY (tenant_id, extension_id) REFERENCES public.extensions (tenant_id, id) ON DELETE CASCADE,
    CONSTRAINT queue_members_missed_check CHECK (missed >= 0)
);
CREATE INDEX queue_members_by_extension ON public.queue_members (tenant_id, extension_id);

CREATE TABLE public.queue_turns (
    id UUID PRIMARY KEY,
    tenant_id UUID NOT NULL,
    queue_id UUID NOT NULL,
    channel_id TEXT NOT NULL,
    channel_name TEXT NOT NULL DEFAULT '',
    caller TEXT NOT NULL DEFAULT '',
    priority INTEGER NOT NULL DEFAULT 0,
    arrived_at TIMESTAMPTZ NOT NULL,
    state TEXT NOT NULL,
    flow_id TEXT NOT NULL DEFAULT '',
    node_id TEXT NOT NULL DEFAULT '',
    fired INTEGER[] NOT NULL DEFAULT '{}',
    answered_by TEXT NOT NULL DEFAULT '',
    -- The member's end of a connected call, so that it is found again after a
    -- restart even when the caller's channel has been replaced.
    member_channel TEXT NOT NULL DEFAULT '',
    -- Empty while the turn is open.
    outcome TEXT NOT NULL DEFAULT '',
    CONSTRAINT queue_turns_queue_fkey
        FOREIGN KEY (tenant_id, queue_id) REFERENCES public.queues (tenant_id, id) ON DELETE CASCADE,
    CONSTRAINT queue_turns_state_check CHECK (state IN ('waiting', 'branch', 'connecting', 'connected', 'ended')),
    CONSTRAINT queue_turns_outcome_check CHECK (outcome IN ('', 'answered', 'abandoned', 'full', 'nobody', 'left', 'unavailable', 'lost')),
    CONSTRAINT queue_turns_ended_outcome_check CHECK ((state = 'ended') = (outcome <> ''))
);
-- A channel has at most one open turn.
CREATE UNIQUE INDEX queue_turns_open_channel ON public.queue_turns (channel_id) WHERE state <> 'ended';
CREATE INDEX queue_turns_by_queue ON public.queue_turns (tenant_id, queue_id);

-- Owners and admins may manage queues, as they may extensions.
INSERT INTO public.role_permissions (tenant_id, role_name, permission)
SELECT r.tenant_id, r.name, 'queues.manage'
  FROM public.roles r
 WHERE r.name IN ('owner', 'admin')
ON CONFLICT DO NOTHING;

ALTER TABLE public.queues OWNER TO echopbx_migrator;
ALTER TABLE public.queue_members OWNER TO echopbx_migrator;
ALTER TABLE public.queue_turns OWNER TO echopbx_migrator;
GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE public.queues, public.queue_members, public.queue_turns TO echopbx_app;

COMMIT;
