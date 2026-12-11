import { useMemo, useState } from "react";
import { Card } from "@astryxdesign/core/Card";
import { VisuallyHidden } from "@astryxdesign/core/VisuallyHidden";
import { HStack, VStack } from "@astryxdesign/core/Stack";
import { Heading, Text } from "@astryxdesign/core/Text";
import { Button } from "@astryxdesign/core/Button";
import { IconButton } from "@astryxdesign/core/IconButton";
import { Icon } from "@astryxdesign/core/Icon";
import { Badge } from "@astryxdesign/core/Badge";
import { Code } from "@astryxdesign/core/Code";
import { StatusDot } from "@astryxdesign/core/StatusDot";
import { Switch } from "@astryxdesign/core/Switch";
import { Tooltip } from "@astryxdesign/core/Tooltip";
import { ProgressBar } from "@astryxdesign/core/ProgressBar";
import { Divider } from "@astryxdesign/core/Divider";
import { Grid } from "@astryxdesign/core/Grid";
import { Table, pixel, proportional } from "@astryxdesign/core/Table";
import type { TableColumn } from "@astryxdesign/core/Table";
import { TextInput } from "@astryxdesign/core/TextInput";
import { Selector } from "@astryxdesign/core/Selector";
import { MultiSelector } from "@astryxdesign/core/MultiSelector";
import { CodeBlock } from "@astryxdesign/core/CodeBlock";
import { Timestamp } from "@astryxdesign/core/Timestamp";
import { useToast } from "@astryxdesign/core/Toast";

import type { DataRule, GatewayGroup, Node, NodesHistoryResponse } from "../lib/types";
import {
  useCreateGatewayGroup,
  useDeleteGatewayGroup,
  useRemoveGatewayInstance,
  useGatewayGroups,
  useNodes,
  useNodesHistory,
  useRotateGatewayToken,
  useTeams,
  useUpdateGatewayGroup,
} from "../lib/hooks";
import { bytes, int } from "../lib/format";
import { Empty, ErrorState, Loading, Page } from "../components/Page";
import { ChartCard, SERIES_COLORS, SeriesLines, chart } from "../components/charts";
import { Confirm, FormActions, FormDialog, SecretDialog } from "../components/dialogs";
import { IconEdit, IconKey, IconPlus, IconTrash } from "../components/icons";

function uptime(seconds: number): string {
  if (!seconds) return "—";
  const d = Math.floor(seconds / 86400);
  const h = Math.floor((seconds % 86400) / 3600);
  const m = Math.floor((seconds % 3600) / 60);
  if (d) return `${d}d ${h}h`;
  if (h) return `${h}h ${m}m`;
  return `${m}m`;
}

// A gateway older than 0.3 isn't sent Vertex or Entra providers, so their
// models fail there until it is upgraded.
function UnservedBadge({ node }: { node: Node }) {
  const names = node.unserved_providers ?? [];
  const text = `${node.name} is older than 0.3 and can't serve ${names.join(", ")}. Requests for their models fail on it until it is upgraded.`;
  return (
    <Tooltip content={text}>
      <span tabIndex={0} role="group" aria-label={text} style={{ display: "inline-flex" }}>
        <Badge variant="warning" label={`skips ${names.length} provider${names.length === 1 ? "" : "s"}`} />
      </span>
    </Tooltip>
  );
}

const IGNORES_ROUTING_HELP =
  "This gateway is older than 0.4.2 and ignores routing strategies and On error settings. It tries backends in list order until it is upgraded.";

function IgnoresRoutingBadge() {
  return (
    <Tooltip content={IGNORES_ROUTING_HELP}>
      <span tabIndex={0} role="group" aria-label={IGNORES_ROUTING_HELP} style={{ display: "inline-flex" }}>
        <Badge variant="warning" label="ignores routing" />
      </span>
    </Tooltip>
  );
}

const OLD_TOKEN_HELP =
  "This gateway joined with a join token that has since been replaced. It keeps working until it restarts or loses its session; after that it cannot join again. Give it the group's new token and restart it.";

function OldTokenBadge() {
  return (
    <Tooltip content={OLD_TOKEN_HELP}>
      <span tabIndex={0} role="group" aria-label={OLD_TOKEN_HELP} style={{ display: "inline-flex" }}>
        <Badge variant="warning" label="old join token" />
      </span>
    </Tooltip>
  );
}

// ── Live cluster (self + peers) ─────────────────────────────────
function ClusterTable() {
  const nodes = useNodes();
  const remove = useRemoveGatewayInstance();
  const showToast = useToast();
  const [removing, setRemoving] = useState<Node | null>(null);

  const columns: TableColumn<Node & Record<string, unknown>>[] = [
    {
      key: "name",
      header: "Node",
      width: proportional(1.3),
      renderCell: (n) => (
        <HStack gap={2} vAlign="center">
          <StatusDot
            variant={n.status === "ok" ? "success" : n.status === "warn" ? "warning" : "error"}
            label={`${n.name} ${n.status}`}
            isPulsing={n.status !== "ok"}
          />
          <VStack gap={0}>
            <HStack gap={1.5} vAlign="center">
              <Text type="body" weight="medium" maxLines={1}>
                {n.name}
              </Text>
              {n.role === "leader" && <Badge variant="purple" label="leader" />}
              {n.role === "gateway" && <Badge variant="neutral" label={n.region ? `${n.group} · ${n.region}` : (n.group ?? "gateway")} />}
            </HStack>
            {n.addr && <Code>{n.addr}</Code>}
            {!!n.unserved_providers?.length && <UnservedBadge node={n} />}
            {n.ignores_routing && <IgnoresRoutingBadge />}
            {n.old_token && <OldTokenBadge />}
          </VStack>
        </HStack>
      ),
    },
    {
      key: "version",
      header: "Version",
      width: pixel(110),
      renderCell: (n) => (
        <HStack gap={1.5} vAlign="center">
          <Text type="supporting">{n.version || "—"}</Text>
          {n.version_skew && <Badge variant="warning" label="skew" />}
        </HStack>
      ),
    },
    { key: "rps", header: "RPS", width: pixel(60), align: "end", renderCell: (n) => int(n.rps) },
    {
      key: "p50_ms",
      header: "p50",
      width: pixel(100),
      align: "end",
      renderCell: (n) => (n.p50_ms ? `${int(n.p50_ms)} ms` : "—"),
    },
    {
      key: "open_connections",
      header: "Connections",
      width: pixel(120),
      align: "end",
      renderCell: (n) => int(n.open_connections),
    },
    { key: "in_flight", header: "In flight", width: pixel(80), align: "end", renderCell: (n) => int(n.in_flight) },
    {
      key: "cpu_pct",
      header: "CPU",
      width: pixel(90),
      renderCell: (n) => (
        <ProgressBar value={n.cpu_pct} max={100} label={`CPU ${Math.round(n.cpu_pct)}%`} isLabelHidden />
      ),
    },
    {
      key: "mem_bytes",
      header: "Memory",
      width: pixel(150),
      renderCell: (n) =>
        n.mem_limit_bytes > 0 ? (
          <VStack gap={1}>
            <Text type="supporting" maxLines={1}>
              {bytes(n.mem_bytes)} / {bytes(n.mem_limit_bytes)}
            </Text>
            <ProgressBar
              value={n.mem_pct}
              max={100}
              label={`Memory ${Math.round(n.mem_pct)}% of the limit`}
              isLabelHidden
            />
          </VStack>
        ) : (
          <Text type="supporting">{n.mem_bytes ? bytes(n.mem_bytes) : "—"}</Text>
        ),
    },
    {
      key: "uptime_s",
      header: "Uptime",
      width: pixel(80),
      align: "end",
      renderCell: (n) => uptime(n.uptime_s),
    },
    {
      key: "actions",
      header: <VisuallyHidden>Actions</VisuallyHidden>,
      width: pixel(96),
      align: "end",
      // Only a gateway that has stopped syncing can be removed from here.
      renderCell: (n) =>
        n.role === "gateway" && n.status === "err" ? (
          <Button label="Remove" variant="ghost" size="sm" onClick={() => setRemoving(n)} />
        ) : null,
    },
  ];

  return (
    <Card padding={0}>
      <VStack gap={0}>
        <HStack padding={4} hAlign="between" vAlign="center">
          <Heading level={4}>Cluster</Heading>
          <Text type="supporting" color="secondary">
            Refreshes automatically
          </Text>
        </HStack>
        <Divider />
        {nodes.isLoading ? (
          <Loading />
        ) : nodes.error ? (
          <ErrorState error={nodes.error} onRetry={() => nodes.refetch()} />
        ) : (nodes.data?.nodes.length ?? 0) === 0 ? (
          <Empty title="No nodes reporting" description="The control plane has not heard from any node yet." />
        ) : (
          <Table
            data={(nodes.data?.nodes ?? []) as Array<Node & Record<string, unknown>>}
            columns={columns}
            idKey="id"
            density="balanced"
            dividers="rows"
            hasHover
            textOverflow="truncate"
          />
        )}
      </VStack>
      <Confirm
        target={removing}
        title="Remove gateway"
        description={`Remove "${removing?.name}" from the cluster? It has stopped syncing. If it is in fact still running, it is refused on its next sync and rejoins on its own as a new gateway, so its history starts over.`}
        actionLabel="Remove"
        isLoading={remove.isPending}
        onCancel={() => setRemoving(null)}
        onConfirm={async () => {
          if (!removing) return;
          try {
            await remove.mutateAsync(removing.id);
            showToast({ body: "Gateway removed" });
          } catch (err) {
            showToast({ body: err instanceof Error ? err.message : "Failed", type: "error" });
          }
          setRemoving(null);
        }}
      />
    </Card>
  );
}

// ── Each gateway's last hour ────────────────────────────────────
const ALL = "";

function clock(ts: number): string {
  return new Date(ts * 1000).toLocaleTimeString("en-US", { hour: "2-digit", minute: "2-digit", hour12: false });
}

/** One row per step over the window, a column per gateway and value; null where a gateway did not sync. */
function historyRows(h: NodesHistoryResponse, ids: string[]) {
  const step = h.step_s;
  const end = Math.floor(Date.now() / 1000 / step) * step;
  const bySample = ids.map((id) => {
    const g = h.gateways.find((x) => x.id === id);
    return new Map((g?.samples ?? []).map((s) => [s.ts, s]));
  });
  const rows: Array<Record<string, unknown>> = [];
  for (let ts = end - h.window_s + step; ts <= end; ts += step) {
    const row: Record<string, unknown> = { label: clock(ts) };
    bySample.forEach((m, i) => {
      const s = m.get(ts);
      row[`c${i}`] = s ? s.open_connections : null;
      row[`f${i}`] = s ? s.in_flight : null;
      row[`m${i}`] = s ? s.mem_bytes : null;
      row[`l${i}`] = s && s.mem_limit_bytes > 0 ? s.mem_limit_bytes : null;
    });
    rows.push(row);
  }
  return rows;
}

function GatewayHistory() {
  const history = useNodesHistory();
  const [picked, setSelected] = useState(ALL);
  const gateways = history.data?.gateways ?? [];
  // A gateway that was scaled in drops out of the history: fall back to all.
  const selected = gateways.some((g) => g.id === picked) ? picked : ALL;
  const shown = selected === ALL ? gateways : gateways.filter((g) => g.id === selected);
  const ids = shown.map((g) => g.id);
  const key = ids.join(",");
  const rows = useMemo(
    () => (history.data ? historyRows(history.data, key ? key.split(",") : []) : []),
    [history.data, key],
  );
  const one = shown.length === 1;
  // By place among all gateways sorted by id, so neighbours get distinct hues
  // and a gateway keeps its colour while the set stays the same, whichever
  // one is picked. A lone gateway takes the accent.
  const byId = gateways.map((g) => g.id).sort();
  const color = (id: string) =>
    gateways.length === 1 ? chart.accent : SERIES_COLORS[byId.indexOf(id) % SERIES_COLORS.length];
  const series = (prefix: string) =>
    shown.map((g, i) => ({
      key: `${prefix}${i}`,
      name: one ? g.name : `${g.group} / ${g.name}`,
      color: color(g.id),
    }));
  const memory = one
    ? [...series("m"), { key: "l0", name: "Limit", color: chart.crit, isDashed: true }]
    : series("m");

  if (history.isLoading) return <Loading />;
  if (history.error) return <ErrorState error={history.error} onRetry={() => history.refetch()} />;

  return (
    <VStack gap={3}>
      <HStack hAlign="between" vAlign="end" gap={3} wrap="wrap">
        <VStack gap={0.5}>
          <Heading level={4}>Last hour</Heading>
          <Text type="supporting" color="secondary">
            The peak of every 10 seconds, as each gateway reports it when it syncs. Kept in this control plane's memory.
          </Text>
        </VStack>
        {gateways.length > 1 && (
          <div style={{ minWidth: 240 }}>
            <Selector
              label="Gateway"
              value={selected}
              onChange={setSelected}
              options={[
                { value: ALL, label: "All gateways" },
                ...gateways.map((g) => ({ value: g.id, label: `${g.group} / ${g.name}` })),
              ]}
              hasSearch={gateways.length > 8}
            />
          </div>
        )}
      </HStack>
      {gateways.length === 0 ? (
        <Card>
          <Empty
            title="No gateway history yet"
            description="Gateways that sync with this control plane appear here within seconds."
          />
        </Card>
      ) : (
        <Grid columns={{ minWidth: 320, repeat: "fit" }} gap={4}>
          <ChartCard title="Open connections" height={200}>
            <SeriesLines data={rows} xKey="label" series={series("c")} formatValue={int} />
          </ChartCard>
          <ChartCard title="In flight" height={200}>
            <SeriesLines data={rows} xKey="label" series={series("f")} formatValue={int} />
          </ChartCard>
          <ChartCard title="Memory" height={200}>
            {rows.some((r) => shown.some((_, i) => Number(r[`m${i}`]) > 0)) ? (
              <SeriesLines data={rows} xKey="label" series={memory} formatValue={bytes} />
            ) : (
              <Empty title="No memory reported" description="Gateways report their memory on Linux." />
            )}
          </ChartCard>
        </Grid>
      )}
    </VStack>
  );
}

function ClusterEvents() {
  const nodes = useNodes();
  const events = nodes.data?.cluster_events ?? [];
  return (
    <Card>
      <VStack gap={3}>
        <Heading level={4}>Cluster events</Heading>
        {events.length === 0 ? (
          <Text type="supporting" color="secondary">
            No recent events.
          </Text>
        ) : (
          <VStack gap={2}>
            {events.slice(0, 12).map((e, i) => (
              <HStack key={i} gap={2} vAlign="start">
                <StatusDot
                  variant={e.level === "err" ? "error" : e.level === "warn" ? "warning" : "neutral"}
                  label={e.level}
                />
                <VStack gap={0}>
                  <Text type="supporting">{e.text}</Text>
                  <Timestamp value={e.ts} format="relative" isLive />
                </VStack>
              </HStack>
            ))}
          </VStack>
        )}
      </VStack>
    </Card>
  );
}

// ── Gateway groups ──────────────────────────────────────────────
function rotateWarning(g: GatewayGroup | null): string {
  if (!g) return "";
  const n = g.live_instances ?? 0;
  const running =
    n === 0
      ? "No gateways are running in this group."
      : `${n} running gateway${n === 1 ? " keeps" : "s keep"} working for now, but ${n === 1 ? "it" : "each one"} needs the new token the next time it restarts or loses its session. Until then it is marked "old join token" on this page.`;
  return `Replace the join token of "${g.name}"? The old token stops working for joins at once. ${running} Put the new token in every gateway of this group, then restart them. It is shown once.`;
}
const DATA_RULES: { value: DataRule; label: string; help: string }[] = [
  {
    value: "inherit",
    label: "Follow the capture policy",
    help: "No extra limit. The capture policy and each destination on Observability decide what is sent.",
  },
  {
    value: "no_content",
    label: "Never capture prompts or responses",
    help: "Destinations get metadata only: model, tokens, cost, latency and status. Prompts and responses never leave these gateways.",
  },
  {
    value: "no_export",
    label: "Never export",
    help: "Nothing from these gateways goes to any destination.",
  },
];
const DATA_RULE_NOTE = "Limits what goes to telemetry destinations. Usage, budgets and rate limits are not affected.";

function GroupForm({
  group,
  onClose,
  onToken,
}: {
  group?: GatewayGroup;
  onClose: () => void;
  onToken: (t: string) => void;
}) {
  const teams = useTeams();
  const create = useCreateGatewayGroup();
  const update = useUpdateGatewayGroup();
  const showToast = useToast();
  const [name, setName] = useState(group?.name ?? "");
  const [region, setRegion] = useState(group?.region ?? "");
  const [strict, setStrict] = useState(group?.strict_region ?? false);
  const [allowed, setAllowed] = useState<string[]>(group?.allowed_teams ?? []);
  const [rule, setRule] = useState<DataRule>(group?.data_rule ?? "inherit");

  async function submit(e: React.FormEvent) {
    e.preventDefault();
    const body = {
      name: name.trim(),
      region: region.trim(),
      strict_region: strict && !!region.trim(),
      allowed_teams: allowed.length ? allowed : null,
      data_rule: rule,
    };
    try {
      if (group) {
        await update.mutateAsync({ id: group.id, ...body });
        showToast({ body: "Gateway group saved" });
      } else {
        const res = (await create.mutateAsync(body)) as { join_token: string };
        onToken(res.join_token);
      }
      onClose();
    } catch (err) {
      showToast({ body: err instanceof Error ? err.message : "Failed", type: "error" });
    }
  }

  const teamOptions = (teams.data ?? []).map((t) => ({ value: t.id, label: t.name }));
  return (
    <form onSubmit={submit} noValidate>
      <VStack gap={4}>
        <TextInput
          label="Name"
          value={name}
          onChange={setName}
          placeholder="eu-west"
          description="Shown here and on each gateway's requests"
          isRequired
          hasAutoFocus
        />
        <TextInput
          label="Region"
          value={region}
          onChange={setRegion}
          placeholder="eu"
          description="Gateways try deployments with the same region first. Empty: no preference."
        />
        {region.trim() && (
          <Switch
            label="Only this region"
            description="These gateways never use deployments in other regions, and are not sent their credentials. A model with no deployment here is not served by them."
            value={strict}
            onChange={setStrict}
          />
        )}
        <MultiSelector
          label="Teams"
          value={allowed}
          onChange={setAllowed}
          options={teamOptions}
          placeholder="Every team"
          triggerDisplay="badges"
          hasSearch={teamOptions.length > 8}
          description="Only these teams' keys, and their members' own keys, work on these gateways. None selected: every team."
        />
        <Selector
          label="Telemetry"
          value={rule}
          onChange={(v) => setRule(v as DataRule)}
          options={DATA_RULES}
          description={`${DATA_RULES.find((r) => r.value === rule)?.help} ${DATA_RULE_NOTE}`}
        />
        <FormActions
          onCancel={onClose}
          submitLabel={group ? "Save" : "Create group"}
          isLoading={create.isPending || update.isPending}
          isDisabled={!name.trim()}
        />
      </VStack>
    </form>
  );
}

function JoinTokenDialog({ token, onClose }: { token: string; onClose: () => void }) {
  const run = `docker run -p 8080:8080 \\
  -e LLMR_CONTROL_PLANE_URL=${window.location.origin} \\
  -e LLMR_JOIN_TOKEN=${token} \\
  ghcr.io/exitcodenihil/llm-router-gateway`;
  return (
    <SecretDialog secret={token} onClose={onClose} title="Gateway group ready" noun="join token">
      <VStack gap={2}>
        <Text type="supporting" color="secondary">
          Start as many gateways as you like with this token. Each one joins the group, takes its config from here and
          reports its usage back.
        </Text>
        <CodeBlock code={run} language="bash" width="100%" isWrapped />
      </VStack>
    </SecretDialog>
  );
}

function GatewayGroups({ onNew }: { onNew: () => void }) {
  const groups = useGatewayGroups();
  const teams = useTeams();
  const rotate = useRotateGatewayToken();
  const del = useDeleteGatewayGroup();
  const showToast = useToast();
  const [editing, setEditing] = useState<GatewayGroup | null>(null);
  const [rotating, setRotating] = useState<GatewayGroup | null>(null);
  const [deleting, setDeleting] = useState<GatewayGroup | null>(null);
  const [token, setToken] = useState<string | null>(null);

  const teamName = (id: string) => teams.data?.find((t) => t.id === id)?.name ?? id.slice(0, 8);
  const columns: TableColumn<GatewayGroup & Record<string, unknown>>[] = [
    {
      key: "name",
      header: "Group",
      width: proportional(1.2),
      renderCell: (g) => (
        <HStack gap={1.5} vAlign="center">
          <Text type="body" weight="medium" maxLines={1}>
            {g.name}
          </Text>
          {g.region && <Badge variant="neutral" label={g.strict_region ? `${g.region} only` : g.region} />}
        </HStack>
      ),
    },
    {
      key: "allowed_teams",
      header: "Teams",
      width: proportional(1.4),
      renderCell: (g) => (
        <Text type="supporting" maxLines={1}>
          {g.allowed_teams?.length ? g.allowed_teams.map(teamName).join(", ") : "Every team"}
        </Text>
      ),
    },
    {
      key: "data_rule",
      header: "Telemetry",
      width: pixel(150),
      renderCell: (g) =>
        g.data_rule === "inherit" ? (
          <Text type="supporting" color="secondary">
            Capture policy
          </Text>
        ) : (
          <Badge variant="warning" label={g.data_rule === "no_export" ? "never exported" : "no content"} />
        ),
    },
    {
      key: "live_instances",
      header: "Running",
      width: pixel(90),
      align: "end",
      renderCell: (g) => int(g.live_instances),
    },
    {
      key: "actions",
      header: <VisuallyHidden>Actions</VisuallyHidden>,
      width: pixel(124),
      align: "end",
      renderCell: (g) => (
        <HStack gap={0.5} hAlign="end">
          <IconButton label={`Edit ${g.name}`} variant="ghost" size="sm" icon={<Icon icon={IconEdit} size="sm" />} onClick={() => setEditing(g)} />
          <IconButton label={`New join token for ${g.name}`} variant="ghost" size="sm" icon={<Icon icon={IconKey} size="sm" />} onClick={() => setRotating(g)} />
          <IconButton label={`Delete ${g.name}`} variant="ghost" size="sm" icon={<Icon icon={IconTrash} size="sm" />} onClick={() => setDeleting(g)} />
        </HStack>
      ),
    },
  ];

  return (
    <Card padding={0}>
      <VStack gap={0}>
        <HStack padding={4} hAlign="between" vAlign="center">
          <Heading level={4}>Gateway groups</Heading>
        </HStack>
        <Divider />
        {groups.isLoading ? (
          <Loading />
        ) : groups.error ? (
          <ErrorState error={groups.error} onRetry={() => groups.refetch()} />
        ) : (groups.data?.length ?? 0) === 0 ? (
          <Empty
            title="No gateway groups"
            description="Create a group to get a join token, then start gateways with it wherever your traffic is."
            action={<Button label="New group" variant="primary" icon={<Icon icon={IconPlus} size="sm" />} onClick={onNew} />}
          />
        ) : (
          <Table
            data={(groups.data ?? []) as Array<GatewayGroup & Record<string, unknown>>}
            columns={columns}
            idKey="id"
            density="balanced"
            dividers="rows"
            hasHover
            textOverflow="truncate"
          />
        )}
      </VStack>

      {editing && (
        <FormDialog isOpen onClose={() => setEditing(null)} title={`Edit ${editing.name}`}>
          <GroupForm group={editing} onClose={() => setEditing(null)} onToken={setToken} />
        </FormDialog>
      )}
      {token && <JoinTokenDialog token={token} onClose={() => setToken(null)} />}
      <Confirm
        target={rotating}
        title="New join token"
        description={rotateWarning(rotating)}
        actionLabel="Replace token"
        isLoading={rotate.isPending}
        onCancel={() => setRotating(null)}
        onConfirm={async () => {
          if (!rotating) return;
          try {
            const res = (await rotate.mutateAsync(rotating.id)) as { join_token: string };
            setToken(res.join_token);
          } catch (err) {
            showToast({ body: err instanceof Error ? err.message : "Failed", type: "error" });
          }
          setRotating(null);
        }}
      />
      <Confirm
        target={deleting}
        title="Delete gateway group"
        description={`Delete "${deleting?.name}"? Its gateways stop getting config at once and stop serving within 15 minutes.`}
        actionLabel="Delete"
        isLoading={del.isPending}
        onCancel={() => setDeleting(null)}
        onConfirm={async () => {
          if (!deleting) return;
          try {
            await del.mutateAsync(deleting.id);
            showToast({ body: "Gateway group deleted" });
          } catch (err) {
            showToast({ body: err instanceof Error ? err.message : "Failed", type: "error" });
          }
          setDeleting(null);
        }}
      />
    </Card>
  );
}

export default function Gateways() {
  const [showGroupForm, setShowGroupForm] = useState(false);
  const [joinToken, setJoinToken] = useState<string | null>(null);
  const newGroup = () => setShowGroupForm(true);

  return (
    <Page
      eyebrow="Operations"
      title="Gateways"
      description="Gateways serve your traffic close to your users and take their config from here. Each group has one join token; start as many gateways with it as you need."
      action={<Button label="New group" variant="primary" icon={<Icon icon={IconPlus} size="sm" />} onClick={newGroup} />}
    >
      <VStack gap={4}>
        <ClusterTable />
        <GatewayHistory />
        <GatewayGroups onNew={newGroup} />
        <ClusterEvents />
      </VStack>

      {showGroupForm && (
        <FormDialog isOpen onClose={() => setShowGroupForm(false)} title="New gateway group">
          <GroupForm onClose={() => setShowGroupForm(false)} onToken={setJoinToken} />
        </FormDialog>
      )}
      {joinToken && <JoinTokenDialog token={joinToken} onClose={() => setJoinToken(null)} />}
    </Page>
  );
}
