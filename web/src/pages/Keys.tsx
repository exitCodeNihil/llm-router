import { useMemo, useState } from "react";
import { Card } from "@astryxdesign/core/Card";
import { VisuallyHidden } from "@astryxdesign/core/VisuallyHidden";
import { HStack, VStack } from "@astryxdesign/core/Stack";
import { Text } from "@astryxdesign/core/Text";
import { Button } from "@astryxdesign/core/Button";
import { IconButton } from "@astryxdesign/core/IconButton";
import { Badge } from "@astryxdesign/core/Badge";
import { Switch } from "@astryxdesign/core/Switch";
import { Icon } from "@astryxdesign/core/Icon";
import { Code } from "@astryxdesign/core/Code";
import { Table, pixel, proportional } from "@astryxdesign/core/Table";
import type { TableColumn } from "@astryxdesign/core/Table";
import { TextInput } from "@astryxdesign/core/TextInput";
import { Selector } from "@astryxdesign/core/Selector";
import { MultiSelector } from "@astryxdesign/core/MultiSelector";
import { Timestamp } from "@astryxdesign/core/Timestamp";
import { Tooltip } from "@astryxdesign/core/Tooltip";
import { SegmentedControl, SegmentedControlItem } from "@astryxdesign/core/SegmentedControl";
import { useToast } from "@astryxdesign/core/Toast";

import type { ApiKey, Me, TelemetryDestination, TelemetryPolicy } from "../lib/types";
import {
  useChatModels,
  useCreateKey,
  useDeleteKey,
  useDeployments,
  useDestinations,
  useKeysPage,
  useRotateKey,
  useTeams,
  useTelemetry,
  useUpdateKey,
} from "../lib/hooks";
import { budgetLabel, dateTime } from "../lib/format";
import { Empty, ErrorState, Loading, Page } from "../components/Page";
import { Confirm, FormActions, FormDialog } from "../components/dialogs";
import { ConnectDialog } from "../components/connect";
import {
  ModelsCell,
  limitsInvalid,
  LimitsFields,
  TagChips,
  TagsInput,
  emptyLimits,
  limitsFrom,
  limitsPayload,
  type LimitsState,
} from "../components/forms";
import {
  IconEdit,
  IconPlus,
  IconRotate,
  IconTerminal,
  IconTrash,
} from "../components/icons";
import { LoadMore, SearchBox, useServerSearch } from "../components/tables";
import { EntityPicker } from "../components/EntityPicker";

type OwnerType = "self" | "team" | "user";

/**
 * What key creation (or rotation) hands back: the secret and the models it
 * was scoped to. A rotation also says until when the old secret works.
 */
type Created = {
  key: string;
  models: string[] | null;
  rotated?: { oldUntil: string | null };
};

/** When the old secret stops working, in hours from now. */
const GRACE_OPTIONS = [
  { value: "0", label: "Now" },
  { value: "1", label: "1 hour" },
  { value: "24", label: "24 hours" },
  { value: "168", label: "7 days" },
];

function RotateForm({
  apiKey,
  onClose,
  onSecret,
}: {
  apiKey: ApiKey;
  onClose: () => void;
  onSecret: (c: Created) => void;
}) {
  const rotate = useRotateKey();
  const showToast = useToast();
  const [grace, setGrace] = useState("24");

  async function submit(e: React.FormEvent) {
    e.preventDefault();
    try {
      const res = await rotate.mutateAsync({ id: apiKey.id, grace_hours: Number(grace) });
      onClose();
      onSecret({
        key: res.key,
        models: apiKey.allowed_models,
        rotated: { oldUntil: res.old_key_expires_at },
      });
    } catch (err) {
      showToast({ body: err instanceof Error ? err.message : "Failed", type: "error" });
    }
  }

  return (
    <form onSubmit={submit}>
      <VStack gap={4}>
        <SegmentedControl
          label="The old secret stops working"
          size="sm"
          value={grace}
          onChange={setGrace}
        >
          {GRACE_OPTIONS.map((o) => (
            <SegmentedControlItem key={o.value} value={o.value} label={o.label} />
          ))}
        </SegmentedControl>
        <Text type="supporting" color="secondary">
          {grace === "0"
            ? "Clients still on the old secret, or one from an earlier rotation, fail from now on. Use this when a key has leaked."
            : "Both secrets work until then, so clients can move over without an outage. The key keeps its limits, usage and id."}
        </Text>
        <FormActions onCancel={onClose} submitLabel="Rotate" isLoading={rotate.isPending} />
      </VStack>
    </form>
  );
}

function ownerLabel(k: ApiKey): string {
  const teamName = k.team_name ?? undefined;
  const userEmail = k.user_email ?? undefined;
  // A member's team key names both: the team pays, and so does the member.
  if (k.team_id && k.user_id)
    return `Team · ${teamName ?? "?"} · ${userEmail ?? "member"}`;
  if (k.team_id) return teamName ? `Team · ${teamName}` : "Team";
  if (k.user_id) return userEmail ?? "User";
  return "—";
}

/**
 * Whether telemetry export applies to this key under the current settings.
 * The policy says what may leave; content only leaves for a destination that
 * takes it, so without an enabled one in content mode it is metadata at most.
 * Destinations still loading (undefined) leave the policy's answer as is.
 */
function evalTrace(
  k: ApiKey,
  t: TelemetryPolicy | undefined,
  dests: TelemetryDestination[] | undefined,
): { capture: "content" | "meta" | "none"; rule?: string } {
  const r = policyTrace(k, t);
  const takesContent = !dests || dests.some((d) => d.enabled && d.content_mode === "content");
  return r.capture === "content" && !takesContent ? { ...r, capture: "meta" } : r;
}

function policyTrace(
  k: ApiKey,
  t: TelemetryPolicy | undefined,
): { capture: "content" | "meta" | "none"; rule?: string } {
  if (!t || t.mode === "off") return { capture: "none" };
  if (t.mode !== "by_rule")
    return { capture: t.capture_content ? "content" : "meta" };
  const rule = t.rules
    .filter((r) => r.enabled)
    .sort((a, b) => a.order - b.order)
    .find((r) =>
      r.scope_type === "key"
        ? r.scope_value === k.id
        : r.scope_type === "team"
          ? r.scope_value === k.team_id
          : r.scope_type === "user"
            ? r.scope_value === k.user_id
            : (k.tags?.includes(r.scope_value) ?? false),
    );
  return rule ? { capture: rule.capture, rule: rule.id } : { capture: "none" };
}

function TraceBadge({
  capture,
  rule,
}: {
  capture: "content" | "meta" | "none";
  rule?: string;
}) {
  if (capture === "none")
    return (
      <Text type="supporting" color="secondary">
        off
      </Text>
    );
  const label = capture === "content" ? "content" : "meta";
  const badge = (
    <Badge
      variant={capture === "content" ? "purple" : "neutral"}
      label={label}
    />
  );
  return rule ? (
    <Tooltip content={`Matched rule ${rule}`}>{badge}</Tooltip>
  ) : (
    badge
  );
}

// ── Create / edit form ──────────────────────────────────────────
function KeyForm({
  me,
  editing,
  onClose,
  onSecret,
}: {
  me: Me;
  editing: ApiKey | null;
  onClose: () => void;
  onSecret: (s: Created) => void;
}) {
  const create = useCreateKey();
  const update = useUpdateKey();
  const showToast = useToast();
  const teams = useTeams();
  // Admins pick from the routing table; everyone else from the alias list
  // the playground uses, which is what a member's key can call anyway.
  const deployments = useDeployments(me.is_admin);
  const chatModels = useChatModels();

  const canSelf = Boolean(me.user_id);
  const [name, setName] = useState(editing?.name ?? "");
  const [customKey, setCustomKey] = useState("");
  const [ownerType, setOwnerType] = useState<OwnerType>(
    editing?.team_id
      ? "team"
      : editing?.user_id && editing.user_id !== me.user_id
        ? "user"
        : canSelf
          ? "self"
          : me.is_admin
            ? "user"
            : "team",
  );
  const [teamId, setTeamId] = useState(editing?.team_id ?? "");
  const [userId, setUserId] = useState(editing?.user_id ?? "");
  const [selectedModels, setSelectedModels] = useState<string[]>(
    editing?.allowed_models ?? [],
  );
  const [expires, setExpires] = useState(
    editing?.expires_at?.slice(0, 10) ?? "",
  );
  const [tags, setTags] = useState<string[]>(editing?.tags ?? []);
  const [limits, setLimits] = useState<LimitsState>(
    editing ? limitsFrom(editing) : emptyLimits,
  );

  const aliases = useMemo(
    () =>
      me.is_admin
        ? [...new Set((deployments.data ?? []).map((d) => d.model_name))].sort()
        : [...(chatModels.data ?? [])].sort(),
    [deployments.data, chatModels.data, me.is_admin],
  );
  // Budgets and rate limits on a key are set by an admin, or by the admin of
  // the team that owns it; a member capping their own key is no cap.
  const limitsTeam = editing
    ? editing.team_id
    : ownerType === "team"
      ? teamId
      : null;
  const canSetLimits =
    me.is_admin || (!!limitsTeam && me.team_roles[limitsTeam] === "admin");
  const expiresInvalid = !!expires && Number.isNaN(new Date(expires).getTime());

  // Admins may mint keys for any team; everyone else for teams they belong to
  // (the key then spends against the team and against them).
  const adminTeams = useMemo(
    () =>
      (teams.data ?? []).filter((t) => me.is_admin || t.id in me.team_roles),
    [teams.data, me],
  );

  const busy = create.isPending || update.isPending;

  const ownerOptions = [
    ...(canSelf ? [{ value: "self", label: "Just me" }] : []),
    ...(adminTeams.length ? [{ value: "team", label: "A team I'm in" }] : []),
    ...(me.is_admin ? [{ value: "user", label: "Another user" }] : []),
  ];

  async function submit(e: React.FormEvent) {
    e.preventDefault();
    try {
      const base = {
        name: name.trim(),
        // null (not undefined) so clearing the selection on edit clears in the DB
        allowed_models: selectedModels.length ? selectedModels : null,
        tags,
        // null so that clearing the date on edit actually clears it
        expires_at: expires ? new Date(expires).toISOString() : null,
        ...(canSetLimits ? limitsPayload(limits) : {}),
      };
      if (editing) {
        await update.mutateAsync({ id: editing.id, ...base });
        showToast({ body: "Key updated" });
      } else {
        const owner =
          ownerType === "team"
            ? { team_id: teamId }
            : ownerType === "user"
              ? { user_id: userId }
              : { user_id: me.user_id };
        if (!owner.team_id && !owner.user_id) {
          showToast({ body: "Choose an owner for the key", type: "error" });
          return;
        }
        const res = await create.mutateAsync({
          ...base,
          ...owner,
          ...(me.custom_keys && customKey.trim() ? { key: customKey.trim() } : {}),
        });
        onSecret({
          key: (res as { key: string }).key,
          models: base.allowed_models,
        });
      }
      onClose();
    } catch (err) {
      showToast({
        body: err instanceof Error ? err.message : "Failed to save key",
        type: "error",
      });
    }
  }

  const ownerMissing =
    !editing &&
    ((ownerType === "team" && !teamId) || (ownerType === "user" && !userId));

  return (
    <form onSubmit={submit} noValidate>
      <VStack gap={4}>
        <TextInput
          label="Name"
          value={name}
          onChange={setName}
          placeholder="e.g. production-backend"
          isRequired
          hasAutoFocus
        />

        {!editing && me.custom_keys && (
          <TextInput
            label="Key value"
            type="password"
            value={customKey}
            onChange={setCustomKey}
            placeholder="Generated when blank"
            isOptional
            description="A key from another platform, so its clients keep working unchanged. 20 to 256 characters. Rotate it to a generated key once the move is done."
            status={
              customKey.trim() && customKey.trim().length < 20
                ? { type: "error", message: "At least 20 characters" }
                : undefined
            }
          />
        )}

        {!editing && (
          <Selector
            label="Spends against"
            description="Whose budget this key draws on. A team key also counts against you and uses the team's models."
            value={ownerType}
            onChange={(v) => setOwnerType(v as OwnerType)}
            options={ownerOptions}
          />
        )}

        {!editing && ownerType === "team" && (
          <Selector
            label="Team"
            value={teamId}
            onChange={setTeamId}
            placeholder="Select a team…"
            isRequired
            hasSearch={adminTeams.length > 8}
            options={adminTeams.map((t) => ({ value: t.id, label: t.name }))}
          />
        )}

        {!editing && ownerType === "user" && (
          <EntityPicker
            kind="user"
            label="User"
            value={userId}
            onChange={setUserId}
            placeholder="Search users…"
            isRequired
          />
        )}

        {aliases.length > 0 ? (
          <MultiSelector
            label="Allowed models"
            value={selectedModels}
            onChange={setSelectedModels}
            options={aliases.map((a) => ({ value: a, label: a }))}
            placeholder="All models"
            triggerDisplay="badges"
            hasSearch={aliases.length > 8}
            hasSelectAll
            description="None selected = access to every model"
          />
        ) : (
          <TextInput
            label="Allowed models"
            value={selectedModels.join(", ")}
            onChange={(v) =>
              setSelectedModels(
                v
                  .split(",")
                  .map((s) => s.trim())
                  .filter(Boolean),
              )
            }
            placeholder="gpt-4o, claude-sonnet-5 (comma-separated)"
            description="No models yet — enter model names manually"
          />
        )}

        {canSetLimits ? (
          <LimitsFields value={limits} onChange={setLimits} />
        ) : (
          <Text type="supporting" color="secondary">
            Budget and rate limits come from your account
            {limitsTeam ? " and team" : ""}; an admin sets them.
          </Text>
        )}

        <TextInput
          label="Expires"
          type="text"
          value={expires}
          onChange={setExpires}
          placeholder="YYYY-MM-DD"
          isOptional
          description="Blank = never expires"
          status={
            expires && Number.isNaN(new Date(expires).getTime())
              ? { type: "error", message: "Use YYYY-MM-DD" }
              : undefined
          }
        />

        <TagsInput
          value={tags}
          onChange={setTags}
          description="Group and scope by label, e.g. prod, debug"
        />

        <FormActions
          onCancel={onClose}
          submitLabel={editing ? "Save changes" : "Create key"}
          isLoading={busy}
          isDisabled={
            !name.trim() ||
            ownerMissing ||
            expiresInvalid ||
            (canSetLimits && limitsInvalid(limits))
          }
        />
      </VStack>
    </form>
  );
}

// ── Page ────────────────────────────────────────────────────────
export default function Keys({ me }: { me: Me }) {
  const search = useServerSearch();
  const keys = useKeysPage({ q: search.q });
  const rows = useMemo(() => keys.data?.pages.flatMap((p) => p.items) ?? [], [keys.data]);
  const del = useDeleteKey();
  const update = useUpdateKey();
  const showToast = useToast();
  const telemetry = useTelemetry(me.is_admin).data;
  const destinations = useDestinations(me.is_admin).data;
  // Mirrors canManageKey server-side: admins, the owning team's admins, and
  // the personal owner. Everyone else gets a read-only row.
  const canManage = (k: ApiKey) =>
    me.is_admin ||
    (k.team_id
      ? me.team_roles[k.team_id] === "admin"
      : k.user_id === me.user_id);

  const [showForm, setShowForm] = useState(false);
  const [editing, setEditing] = useState<ApiKey | null>(null);
  const [secret, setSecret] = useState<Created | null>(null);
  const [connecting, setConnecting] = useState<ApiKey | null>(null);
  const [deleting, setDeleting] = useState<ApiKey | null>(null);
  const [rotating, setRotating] = useState<ApiKey | null>(null);

  const openCreate = () => {
    setEditing(null);
    setShowForm(true);
  };

  // Confirmed rather than applied on click: one stray tap on a row switch
  // either cuts off a live integration or hands access back.
  const [toggling, setToggling] = useState<ApiKey | null>(null);

  async function toggleDisabled(k: ApiKey) {
    try {
      await update.mutateAsync({ id: k.id, disabled: !k.disabled });
      showToast({ body: k.disabled ? "Key enabled" : "Key disabled" });
    } catch (err) {
      showToast({
        body: err instanceof Error ? err.message : "Failed",
        type: "error",
      });
    }
  }

  const columns: TableColumn<ApiKey & Record<string, unknown>>[] = [
    {
      key: "name",
      header: "Name",
      width: proportional(1.4),
      renderCell: (k) => (
        <VStack gap={0}>
          <Text type="body" weight="medium" maxLines={1}>
            {k.name || "—"}
          </Text>
          <Code>{k.key_prefix}…</Code>
          {k.old_key_expires_at && !k.disabled && (
            <Text type="supporting" color="secondary" maxLines={1}>
              Old key works until {dateTime(k.old_key_expires_at)}
            </Text>
          )}
        </VStack>
      ),
    },
    {
      key: "owner",
      header: "Owner",
      width: proportional(2),
      renderCell: (k) => ownerLabel(k),
    },
    {
      key: "allowed_models",
      header: "Models",
      width: pixel(96),
      renderCell: (k) => <ModelsCell models={k.allowed_models} />,
    },
    {
      key: "tags",
      header: "Tags",
      width: proportional(1),
      renderCell: (k) => <TagChips tags={k.tags} />,
    },
    {
      key: "trace",
      header: "Trace",
      width: pixel(96),
      renderCell: (k) => <TraceBadge {...evalTrace(k, telemetry, destinations)} />,
    },
    {
      key: "budget_usd",
      header: "Budget",
      width: pixel(120),
      renderCell: (k) => budgetLabel(k.budget_usd, k.budget_period),
    },
    {
      key: "expires_at",
      header: "Expires",
      width: pixel(110),
      renderCell: (k) =>
        k.expires_at ? (
          <Timestamp value={k.expires_at} format="date" />
        ) : (
          "Never"
        ),
    },
    {
      key: "disabled",
      header: "Status",
      width: pixel(92),
      // The switch *is* the status for anyone who may flip it; a badge for
      // everyone else. Keeping it out of the actions cell keeps that cell
      // narrow enough to stay on screen at laptop widths.
      renderCell: (k) =>
        canManage(k) ? (
          <Switch
            label={k.disabled ? `Enable ${k.name}` : `Disable ${k.name}`}
            isLabelHidden
            value={!k.disabled}
            changeAction={() => setToggling(k)}
          />
        ) : k.disabled ? (
          <Badge variant="error" label="disabled" />
        ) : (
          <Badge variant="success" label="active" />
        ),
    },
    {
      key: "actions",
      header: <VisuallyHidden>Actions</VisuallyHidden>,
      width: pixel(152),
      align: "end",
      renderCell: (k) => (
        <HStack gap={1} vAlign="center" hAlign="end">
          <IconButton
            label={`Connect a client with ${k.name}`}
            variant="ghost"
            size="sm"
            icon={<Icon icon={IconTerminal} size="sm" />}
            onClick={() => setConnecting(k)}
          />
          {canManage(k) && (
            <>
              <IconButton
                label={`Edit ${k.name}`}
                variant="ghost"
                size="sm"
                icon={<Icon icon={IconEdit} size="sm" />}
                onClick={() => {
                  setEditing(k);
                  setShowForm(true);
                }}
              />
              <IconButton
                label={`Rotate ${k.name}`}
                variant="ghost"
                size="sm"
                icon={<Icon icon={IconRotate} size="sm" />}
                onClick={() => setRotating(k)}
              />
              <IconButton
                label={`Delete ${k.name}`}
                variant="ghost"
                size="sm"
                icon={<Icon icon={IconTrash} size="sm" />}
                onClick={() => setDeleting(k)}
              />
            </>
          )}
        </HStack>
      ),
    },
  ];

  // Trace policy is admin data; members would only ever see "off".
  const visibleColumns = me.is_admin
    ? columns
    : columns.filter((c) => c.key !== "trace");

  const newKeyButton = (
    <Button
      label="New key"
      variant="primary"
      icon={<Icon icon={IconPlus} size="sm" />}
      onClick={openCreate}
    />
  );

  return (
    <Page
      eyebrow="Access"
      title="API Keys"
      description="Virtual keys clients use to call the gateway. Scope models, budgets, and rate limits per key."
      action={
        <HStack gap={2} vAlign="center">
          <SearchBox
            value={search.query}
            onChange={search.setQuery}
            placeholder="Search keys…"
          />
          {newKeyButton}
        </HStack>
      }
    >
      <Card padding={0}>
        {keys.isLoading ? (
          <Loading />
        ) : keys.error ? (
          <ErrorState error={keys.error} onRetry={() => keys.refetch()} />
        ) : rows.length === 0 ? (
          search.q ? (
            <Empty title="No matching keys" description="Search looks at name, prefix and owner." />
          ) : (
            <Empty
              title="No API keys yet"
              description="Create a key to let a client call the gateway with scoped budgets and limits."
              action={newKeyButton}
            />
          )
        ) : (
          <VStack gap={0}>
            <Table
              data={rows as Array<ApiKey & Record<string, unknown>>}
              columns={visibleColumns}
              idKey="id"
              density="balanced"
              dividers="rows"
              hasHover
              textOverflow="truncate"
            />
            <LoadMore {...keys} />
          </VStack>
        )}
      </Card>

      {showForm && (
        <FormDialog
          isOpen
          onClose={() => setShowForm(false)}
          title={editing ? "Edit key" : "Create API key"}
          subtitle={
            editing
              ? undefined
              : "The full secret is shown once after creation."
          }
          wide
        >
          <KeyForm
            me={me}
            editing={editing}
            onClose={() => setShowForm(false)}
            onSecret={setSecret}
          />
        </FormDialog>
      )}

      {rotating && (
        <FormDialog
          isOpen
          onClose={() => setRotating(null)}
          title="Rotate key"
          subtitle={`A new secret for "${rotating.name || rotating.key_prefix}", shown once.`}
        >
          <RotateForm apiKey={rotating} onClose={() => setRotating(null)} onSecret={setSecret} />
        </FormDialog>
      )}

      {secret && (
        <ConnectDialog
          secret={secret.key}
          allowedModels={secret.models}
          onClose={() => setSecret(null)}
          {...(secret.rotated && {
            title: "API key rotated",
            subtitle: secret.rotated.oldUntil
              ? `This is the only time the new key is shown. The old one works until ${dateTime(secret.rotated.oldUntil)}.`
              : "This is the only time the new key is shown. The old one no longer works.",
          })}
        />
      )}
      {connecting && (
        <ConnectDialog
          allowedModels={connecting.allowed_models}
          onClose={() => setConnecting(null)}
        />
      )}

      <Confirm
        target={toggling}
        title={toggling?.disabled ? "Enable key" : "Disable key"}
        description={
          toggling?.disabled
            ? `Enable "${toggling?.name || toggling?.key_prefix}"? Clients holding it regain access immediately.`
            : `Disable "${toggling?.name || toggling?.key_prefix}"? Requests using it start failing immediately.`
        }
        actionLabel={toggling?.disabled ? "Enable" : "Disable"}
        isLoading={update.isPending}
        onCancel={() => setToggling(null)}
        onConfirm={async () => {
          if (!toggling) return;
          await toggleDisabled(toggling);
          setToggling(null);
        }}
      />

      <Confirm
        target={deleting}
        title="Delete key"
        description={`Delete "${deleting?.name || deleting?.key_prefix}"? Clients using it will immediately lose access.`}
        isLoading={del.isPending}
        onCancel={() => setDeleting(null)}
        onConfirm={async () => {
          if (!deleting) return;
          try {
            await del.mutateAsync(deleting.id);
            showToast({ body: "Key deleted" });
          } catch (err) {
            showToast({
              body: err instanceof Error ? err.message : "Failed",
              type: "error",
            });
          }
          setDeleting(null);
        }}
      />
    </Page>
  );
}
