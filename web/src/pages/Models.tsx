import { useEffect, useMemo, useRef, useState } from "react";
import { Card } from "@astryxdesign/core/Card";
import { HStack, VStack } from "@astryxdesign/core/Stack";
import { Grid } from "@astryxdesign/core/Grid";
import { Text } from "@astryxdesign/core/Text";
import { Divider } from "@astryxdesign/core/Divider";
import { Button } from "@astryxdesign/core/Button";
import { IconButton } from "@astryxdesign/core/IconButton";
import { Icon } from "@astryxdesign/core/Icon";
import { Code } from "@astryxdesign/core/Code";
import { Badge } from "@astryxdesign/core/Badge";
import { Banner } from "@astryxdesign/core/Banner";
import { Tooltip } from "@astryxdesign/core/Tooltip";
import { Switch } from "@astryxdesign/core/Switch";
import { TextInput } from "@astryxdesign/core/TextInput";
import { NumberInput } from "@astryxdesign/core/NumberInput";
import { Selector } from "@astryxdesign/core/Selector";
import { Typeahead } from "@astryxdesign/core/Typeahead";
import type { SearchableItem } from "@astryxdesign/core/Typeahead";
import {
  SegmentedControl,
  SegmentedControlItem,
} from "@astryxdesign/core/SegmentedControl";
import { Section } from "@astryxdesign/core/Section";
import { useToast } from "@astryxdesign/core/Toast";

import type { Deployment, ModelRouting, Price, ProviderType, RoutingStrategy } from "../lib/types";
import {
  useCreateDeployment,
  useDeleteDeployment,
  useDeployments,
  useModelRouting,
  usePrices,
  useProviderModels,
  useProviders,
  useSetModelRouting,
  useUpdateDeployment,
  useRoutingHealth,
} from "../lib/hooks";
import { money } from "../lib/format";
import { STRATEGIES, onErrorLine, routingOf, routingSummary, shareLabel } from "../lib/routing";
import { Empty, ErrorState, Loading, Page } from "../components/Page";
import { Confirm, FormActions, FormDialog } from "../components/dialogs";
import { IconEdit, IconPlus, IconTrash } from "../components/icons";
import { SearchBox, useTableTools } from "../components/tables";

type PricingMode = "catalog" | "custom";

// Providers whose discovery reports the underlying model, keyed to the price catalog.
const CATALOG_PREFIX: Partial<Record<ProviderType, string>> = {
  anthropic: "anthropic",
  azure: "azure",
  gcp_vertex: "gcp",
  openrouter: "openrouter",
};

/** Placeholder examples that match the provider picked, so an Anthropic
 * provider isn't illustrated with an OpenAI model. */
const EXAMPLES: Partial<Record<ProviderType, { model: string; upstream: string; catalog: string }>> = {
  anthropic: { model: "claude-sonnet-5-5", upstream: "claude-sonnet-5-5", catalog: "anthropic/claude-sonnet-5-5" },
  gcp_vertex: { model: "claude-sonnet-5-5", upstream: "claude-sonnet-5-5", catalog: "gcp/claude-sonnet-5-5" },
  openrouter: { model: "gpt-4o", upstream: "openai/gpt-4o", catalog: "openrouter/openai/gpt-4o" },
};
const DEFAULT_EXAMPLE = { model: "gpt-4o", upstream: "gpt-4o-2024-08-06", catalog: "azure/gpt-4o-2024-08-06" };

function DeploymentForm({
  editing,
  initialModel = "",
  onClose,
}: {
  editing: Deployment | null;
  /** Model name for a new backend added from a model's card. */
  initialModel?: string;
  onClose: () => void;
}) {
  const create = useCreateDeployment();
  const update = useUpdateDeployment();
  const providers = useProviders();
  const showToast = useToast();

  const [providerId, setProviderId] = useState(editing?.provider_id ?? "");
  const [modelName, setModelName] = useState(editing?.model_name ?? initialModel);
  const [upstreamName, setUpstreamName] = useState(
    editing?.upstream_name ?? "",
  );
  const [priority, setPriority] = useState<number>(editing?.priority ?? 0);
  const [weight, setWeight] = useState<number>(editing?.weight ?? 1);
  const [region, setRegion] = useState(editing?.region ?? "");
  const [timeoutS, setTimeoutS] = useState<number | null>(
    editing?.timeout_ms != null ? editing.timeout_ms / 1000 : null,
  );
  const [pricingMode, setPricingMode] = useState<PricingMode>(
    editing && (editing.input_per_1m != null || editing.output_per_1m != null)
      ? "custom"
      : "catalog",
  );
  const [catalogId, setCatalogId] = useState(editing?.catalog_model_id ?? "");
  const [inputPrice, setInputPrice] = useState<number | null>(
    editing?.input_per_1m ?? null,
  );
  const [outputPrice, setOutputPrice] = useState<number | null>(
    editing?.output_per_1m ?? null,
  );
  const [cachedPrice, setCachedPrice] = useState<number | null>(
    editing?.cached_input_per_1m ?? null,
  );

  // Live discovery: ask the provider what it actually serves.
  const discovered = useProviderModels(providerId);
  const selectedProvider = (providers.data ?? []).find(
    (p) => p.id === providerId,
  );

  const example = (selectedProvider && EXAMPLES[selectedProvider.type]) || DEFAULT_EXAMPLE;

  type UpstreamMeta = { model?: string; isManual?: boolean };

  const items: SearchableItem<UpstreamMeta>[] = useMemo(
    () =>
      (discovered.data ?? []).map((d) => ({
        id: d.id,
        label: d.id,
        auxiliaryData: { model: d.model },
      })),
    [discovered.data],
  );

  /**
   * Discovery is best-effort: the provider may be unreachable, may not expose a
   * models endpoint, or may simply not list a deployment yet. Always surface the
   * exact text typed as a selectable option so a name can be entered by hand —
   * otherwise those deployments could not be created at all.
   */
  const searchSource = useMemo(() => {
    const withManualEntry = (
      q: string,
      matches: SearchableItem<UpstreamMeta>[],
    ) => {
      const typed = q.trim();
      if (!typed || matches.some((i) => i.id === typed)) return matches;
      return [
        { id: typed, label: typed, auxiliaryData: { isManual: true } },
        ...matches,
      ];
    };
    return {
      search: (q: string) =>
        withManualEntry(
          q,
          items.filter((i) => i.label.toLowerCase().includes(q.toLowerCase())),
        ).slice(0, 50),
      bootstrap: () => items.slice(0, 20),
    };
  }, [items]);

  const selectedItem = upstreamName
    ? (items.find((i) => i.id === upstreamName) ?? {
        id: upstreamName,
        label: upstreamName,
      })
    : null;

  function pickUpstream(item: SearchableItem<UpstreamMeta> | null) {
    const value = item?.id ?? "";
    setUpstreamName(value);
    if (!value) return;
    const model = item?.auxiliaryData?.model;
    if (!modelName) setModelName(model ?? value);
    // Azure and Vertex report the underlying model — prefill catalog pricing.
    const prefix = selectedProvider && CATALOG_PREFIX[selectedProvider.type];
    if (model && prefix && pricingMode === "catalog" && !catalogId) {
      setCatalogId(`${prefix}/${model}`);
    }
  }

  const busy = create.isPending || update.isPending;

  async function submit(e: React.FormEvent) {
    e.preventDefault();
    const pricing =
      pricingMode === "catalog"
        ? {
            catalog_model_id: catalogId.trim() || null,
            input_per_1m: null,
            output_per_1m: null,
            cached_input_per_1m: null,
          }
        : {
            catalog_model_id: null,
            input_per_1m: inputPrice,
            output_per_1m: outputPrice,
            // Left blank means "this upstream does not discount cache reads",
            // which is not the same as free — keep it null rather than 0.
            cached_input_per_1m: cachedPrice,
          };
    const base = {
      provider_id: providerId,
      model_name: modelName.trim(),
      upstream_name: upstreamName.trim(),
      priority,
      weight,
      region: region.trim(),
      timeout_ms: timeoutS != null && timeoutS > 0 ? Math.round(timeoutS * 1000) : null,
      ...pricing,
    };
    try {
      if (editing) {
        await update.mutateAsync({ id: editing.id, ...base });
        showToast({ body: "Model updated" });
      } else {
        await create.mutateAsync(base);
        showToast({ body: "Model added" });
      }
      onClose();
    } catch (err) {
      showToast({
        body: err instanceof Error ? err.message : "Failed",
        type: "error",
      });
    }
  }

  const upstreamHint = !providerId
    ? "Pick a provider to discover its models"
    : discovered.isLoading
      ? "Asking the provider what it serves…"
      : discovered.isError
        ? "Discovery unavailable — type the name manually"
        : `${items.length} upstream${items.length === 1 ? "" : "s"} available`;

  return (
    <form onSubmit={submit} noValidate>
      <VStack gap={4}>
        <Selector
          label="Provider"
          value={providerId}
          onChange={setProviderId}
          placeholder="Select a provider…"
          isRequired
          options={(providers.data ?? []).map((p) => ({
            value: p.id,
            label: p.name,
          }))}
        />

        {selectedProvider?.auth_mode === "oauth_passthrough" && (
          <Banner
            status="warning"
            title="Not available in the Playground or workspaces"
            description="This provider forwards the caller's own login, so the model only works from clients that send one, such as Claude Code."
          />
        )}

        <Grid columns={{ minWidth: 220, repeat: "fit" }} gap={3}>
          <TextInput
            label="Model name"
            value={modelName}
            onChange={setModelName}
            placeholder={example.model}
            description="What clients send as the model. End with * to match a prefix, e.g. claude-*"
            isRequired
          />
          <Typeahead
            label="Upstream model"
            value={selectedItem}
            onChange={pickUpstream}
            searchSource={searchSource}
            placeholder={example.upstream}
            description={upstreamHint}
            hasEntriesOnFocus
            isRequired
            renderItem={(item) => (
              <VStack gap={0}>
                <Text type="body">{item.label}</Text>
                {item.auxiliaryData?.isManual ? (
                  <Text type="supporting" color="secondary">
                    Use this name as typed
                  </Text>
                ) : (
                  item.auxiliaryData?.model &&
                  item.auxiliaryData.model !== item.id && (
                    <Text type="supporting" color="secondary">
                      {item.auxiliaryData.model}
                    </Text>
                  )
                )}
              </VStack>
            )}
          />
        </Grid>

        <Grid columns={{ minWidth: 160, repeat: "fit" }} gap={3}>
          <NumberInput
            label="Priority"
            value={priority}
            onChange={setPriority}
            description="Backends with the same priority form a tier. Lower tiers are tried first."
            min={0}
          />
          <NumberInput
            label="Weight"
            value={weight}
            onChange={setWeight}
            description="Share inside its tier under Weighted routing. 0: fallback only."
            min={0}
            max={1000}
            isIntegerOnly
          />
          <TextInput
            label="Region"
            value={region}
            onChange={setRegion}
            placeholder="eu"
            description="Gateways in this region try it first"
          />
          <NumberInput
            label="Timeout (s)"
            value={timeoutS}
            onChange={setTimeoutS}
            description="Fail over if no response starts in time; empty: 10 min"
            min={0}
          />
        </Grid>

        <Section variant="muted" padding={3}>
          <VStack gap={3}>
            <SegmentedControl
              label="Pricing mode"
              size="sm"
              value={pricingMode}
              onChange={(v) => setPricingMode(v as PricingMode)}
            >
              <SegmentedControlItem value="catalog" label="Catalog" />
              <SegmentedControlItem value="custom" label="Custom" />
            </SegmentedControl>

            {pricingMode === "catalog" ? (
              <TextInput
                label="Catalog model id"
                value={catalogId}
                onChange={setCatalogId}
                placeholder={example.catalog}
                description="Uses the native price catalog"
              />
            ) : (
              <Grid columns={{ minWidth: 160, repeat: "fit" }} gap={3}>
                <NumberInput
                  label="Input $/1M"
                  value={inputPrice}
                  onChange={setInputPrice}
                  min={0}
                  step={0.01}
                  placeholder="0.00"
                />
                <NumberInput
                  label="Output $/1M"
                  value={outputPrice}
                  onChange={setOutputPrice}
                  min={0}
                  step={0.01}
                  placeholder="0.00"
                />
                <NumberInput
                  label="Cached input $/1M"
                  value={cachedPrice}
                  onChange={setCachedPrice}
                  min={0}
                  step={0.01}
                  placeholder="0.00"
                  description="Blank bills cache reads at the input rate"
                />
              </Grid>
            )}
          </VStack>
        </Section>

        <FormActions
          onCancel={onClose}
          submitLabel={editing ? "Save changes" : "Add model"}
          isLoading={busy}
          isDisabled={!providerId || !modelName.trim() || !upstreamName.trim()}
        />
      </VStack>
    </form>
  );
}

// The rates a backend will actually bill: a custom override, else the catalog.
function ratesOf(d: Deployment, prices: Map<string, Price>) {
  // Both rates, like the gateway: a half-set pair falls through to the catalog.
  const custom = d.input_per_1m != null && d.output_per_1m != null;
  const cat =
    !custom && d.catalog_model_id ? prices.get(d.catalog_model_id) : undefined;
  const input = custom ? (d.input_per_1m ?? 0) : cat?.input_per_1m;
  const output = custom ? (d.output_per_1m ?? 0) : cat?.output_per_1m;
  return { custom, input, output };
}

// Same rule as the gateway: priority, then cheapest, unpriced last, then name.
// Within a model, rows are listed in the order traffic will try them.
function routingOrder(
  a: Deployment,
  b: Deployment,
  prices: Map<string, Price>,
): number {
  if (a.priority !== b.priority) return a.priority - b.priority;
  const ra = ratesOf(a, prices);
  const rb = ratesOf(b, prices);
  const ka =
    ra.input != null && ra.output != null ? ra.input + ra.output : Infinity;
  const kb =
    rb.input != null && rb.output != null ? rb.input + rb.output : Infinity;
  if (ka !== kb) return ka - kb;
  return a.upstream_name.localeCompare(b.upstream_name);
}

// One shape for every row: the rates that will actually be billed, whether
// they come from a custom override or the catalog — a catalog id on its own
// told the reader nothing about the price.
function PricingCell({
  d,
  prices,
}: {
  d: Deployment;
  prices: Map<string, Price>;
}) {
  const { custom, input, output } = ratesOf(d, prices);
  if (input == null || output == null) {
    return (
      <Text type="supporting" color="disabled">
        {d.catalog_model_id
          ? `${d.catalog_model_id} (not in catalog)`
          : "unpriced"}
      </Text>
    );
  }
  return (
    <span className="tnum">
      <Text type="supporting" color="secondary">
        {money(input)} / {money(output)}
        {!custom && " · catalog"}
      </Text>
    </span>
  );
}

interface ModelGroup {
  name: string;
  /** Every backend of the model, enabled or not. */
  count: number;
  /** Enabled backends: one list per priority, lowest first, each in routing order. */
  tiers: Deployment[][];
  disabled: Deployment[];
}

function groupModels(rows: Deployment[], prices: Map<string, Price>): ModelGroup[] {
  const byModel = new Map<string, Deployment[]>();
  for (const d of rows) byModel.set(d.model_name, [...(byModel.get(d.model_name) ?? []), d]);
  const order = (a: Deployment, b: Deployment) => routingOrder(a, b, prices);
  return [...byModel.entries()]
    .sort(([a], [b]) => a.localeCompare(b))
    .map(([name, all]) => {
      const tiers: Deployment[][] = [];
      for (const d of all.filter((x) => x.enabled).sort(order)) {
        const last = tiers[tiers.length - 1];
        if (last && last[0].priority === d.priority) last.push(d);
        else tiers.push([d]);
      }
      return { name, count: all.length, tiers, disabled: all.filter((x) => !x.enabled).sort(order) };
    });
}

/** The weight of one backend: saved when the field loses focus or Enter is pressed. */
function WeightCell({
  d,
  tier,
  onSave,
}: {
  d: Deployment;
  tier: Deployment[];
  onSave: (d: Deployment, weight: number) => Promise<boolean>;
}) {
  const [draft, setDraft] = useState(d.weight);
  // The last value sent, so Enter followed by blur does not save twice.
  const sent = useRef(d.weight);
  useEffect(() => {
    setDraft(d.weight);
    sent.current = d.weight;
  }, [d.weight]);

  async function commit() {
    if (draft === d.weight || draft === sent.current) return;
    sent.current = draft;
    if (!(await onSave(d, draft))) {
      sent.current = d.weight;
      setDraft(d.weight);
    }
  }

  const share = shareLabel(
    tier.map((x) => (x.id === d.id ? { ...x, weight: draft } : x)),
    { ...d, weight: draft },
  );
  return (
    <HStack gap={2} vAlign="center">
      <NumberInput
        label={`Weight of ${d.provider_name}`}
        isLabelHidden
        size="sm"
        width={84}
        value={draft}
        onChange={setDraft}
        onBlur={commit}
        onEnter={commit}
        min={0}
        max={1000}
        isIntegerOnly
      />
      <span className="tnum">
        <Text type="supporting" color="secondary">
          {draft <= 0 ? "fallback only" : (share ?? "")}
        </Text>
      </span>
    </HStack>
  );
}

interface RowActions {
  prices: Map<string, Price>;
  cooling: Map<string, { failures: number; until: string }>;
  passthrough: Set<string>;
  onToggle: (d: Deployment) => void;
  onEdit: (d: Deployment) => void;
  onDelete: (d: Deployment) => void;
  onWeight: (d: Deployment, weight: number) => Promise<boolean>;
}

function BackendRows({
  backends,
  heading,
  weighted,
  tier,
  actions,
}: {
  backends: Deployment[];
  heading?: string;
  weighted: boolean;
  /** The backends sharing a tier with these ones, for the weight shares; none for disabled rows. */
  tier?: Deployment[];
  actions: RowActions;
}) {
  const { prices, cooling, passthrough } = actions;
  return (
    <>
      {heading && <div className="model-tier">{heading}</div>}
      <ul className={`model-rows${weighted ? " model-rows--weighted" : ""}`}>
        {backends.map((d) => {
          const c = cooling.get(d.id);
          const secs = c ? Math.max(0, Math.round((new Date(c.until).getTime() - Date.now()) / 1000)) : 0;
          return (
            <li key={d.id} className="model-row">
              <div className="model-cell-provider">
                <HStack gap={1.5} vAlign="center" wrap="wrap">
                  <Text type="body">{d.provider_name}</Text>
                  {passthrough.has(d.provider_id) && (
                    <Tooltip content="Forwards the caller's own login. Works from Claude Code, not from the Playground or workspaces.">
                      <Badge variant="neutral" label="pass-through" />
                    </Tooltip>
                  )}
                  {c && (
                    <Tooltip
                      content={`${c.failures} consecutive failure${c.failures === 1 ? "" : "s"} — traffic goes to the next backend; retried in ${secs}s`}
                    >
                      <Badge variant="warning" label={`cooling ${secs}s`} />
                    </Tooltip>
                  )}
                </HStack>
              </div>
              <div className="model-cell-upstream">
                <Code>{d.upstream_name}</Code>
              </div>
              {weighted && (
                <div className="model-cell-weight">
                  {tier && tier.length > 1 ? <WeightCell d={d} tier={tier} onSave={actions.onWeight} /> : null}
                </div>
              )}
              <div className="model-cell-pricing">
                <PricingCell d={d} prices={prices} />
              </div>
              <div className="model-cell-enabled">
                <Switch
                  label={`${d.enabled ? "Disable" : "Enable"} ${d.model_name}`}
                  isLabelHidden
                  value={d.enabled}
                  changeAction={() => actions.onToggle(d)}
                />
              </div>
              <div className="model-cell-actions">
                <HStack gap={1} hAlign="end">
                  <IconButton
                    label={`Edit ${d.model_name}`}
                    variant="ghost"
                    size="sm"
                    icon={<Icon icon={IconEdit} size="sm" />}
                    onClick={() => actions.onEdit(d)}
                  />
                  <IconButton
                    label={`Delete ${d.model_name}`}
                    variant="ghost"
                    size="sm"
                    icon={<Icon icon={IconTrash} size="sm" />}
                    onClick={() => actions.onDelete(d)}
                  />
                </HStack>
              </div>
            </li>
          );
        })}
      </ul>
    </>
  );
}

function ModelCard({
  group,
  routing,
  routingLoaded,
  actions,
  onAdd,
  onOnError,
}: {
  group: ModelGroup;
  routing: ModelRouting;
  // False while the saved settings are unknown: a save then would overwrite them with the defaults.
  routingLoaded: boolean;
  actions: RowActions;
  onAdd: (model: string) => void;
  onOnError: (model: string) => void;
}) {
  const setRouting = useSetModelRouting();
  const showToast = useToast();
  // Shown until the save settles, so the selector does not flip back while it is in flight.
  const [pending, setPending] = useState<RoutingStrategy | null>(null);

  const enabled = group.tiers.flat().length;
  const single = enabled <= 1;
  const strategy = pending ?? routing.strategy;
  const weighted = !single && strategy === "weighted";
  const summary = routingSummary(group.tiers, { ...routing, strategy });

  async function changeStrategy(next: RoutingStrategy) {
    if (next === routing.strategy) return;
    setPending(next);
    try {
      await setRouting.mutateAsync({ ...routing, strategy: next });
      showToast({ body: "Routing saved" });
    } catch (err) {
      showToast({ body: err instanceof Error ? err.message : "Failed", type: "error" });
    } finally {
      setPending(null);
    }
  }

  return (
    <Card padding={0}>
      <VStack gap={0}>
        <HStack padding={4} gap={3} hAlign="between" vAlign="center" wrap="wrap">
          <HStack gap={1.5} vAlign="center">
            <Code>{group.name}</Code>
            {group.count > 1 && <Badge variant="neutral" label={`${group.count} backends`} />}
          </HStack>
          <HStack gap={3} vAlign="center" wrap="wrap">
            {single ? (
              <Text type="supporting" color="secondary">
                {enabled === 1 ? "single backend" : "no enabled backend"}
              </Text>
            ) : (
              <HStack gap={2} vAlign="center">
                <Text type="supporting" color="secondary">
                  Routing
                </Text>
                <div style={{ minWidth: 168 }}>
                  <Selector
                    label={`Routing for ${group.name}`}
                    isLabelHidden
                    size="sm"
                    value={strategy}
                    isDisabled={!routingLoaded}
                    onChange={(v) => changeStrategy(v as RoutingStrategy)}
                    options={STRATEGIES.map((s) => ({ value: s.value, label: s.label }))}
                  />
                </div>
              </HStack>
            )}
            <Button
              label={`Add backend to ${group.name}`}
              variant="ghost"
              size="sm"
              icon={<Icon icon={IconPlus} size="sm" />}
              onClick={() => onAdd(group.name)}
            >
              Add backend
            </Button>
          </HStack>
        </HStack>
        {!single && (
          <div style={{ padding: "0 var(--spacing-4) var(--spacing-3)" }}>
            <Text type="supporting" color="secondary">
              {STRATEGIES.find((s) => s.value === strategy)?.help}
            </Text>
          </div>
        )}
        <Divider />
        {group.tiers.map((tier, i) => (
          <BackendRows
            key={tier[0].priority}
            backends={tier}
            tier={tier}
            weighted={weighted}
            heading={group.tiers.length > 1 ? `Tier ${i + 1} · ${i === 0 ? "tried first" : "fallback"}` : undefined}
            actions={actions}
          />
        ))}
        {group.disabled.length > 0 && (
          <BackendRows backends={group.disabled} weighted={weighted} heading="Disabled" actions={actions} />
        )}
        {summary && (
          <>
            <Divider />
            <VStack gap={1.5} padding={4}>
              <Text type="body">{summary}</Text>
              <HStack gap={2} hAlign="between" vAlign="center" wrap="wrap">
                <Text type="supporting" color="secondary">
                  {onErrorLine(routing)}
                </Text>
                <Button
                  label={`Change on error settings for ${group.name}`}
                  variant="ghost"
                  size="sm"
                  isDisabled={!routingLoaded}
                  onClick={() => onOnError(group.name)}
                >
                  Change
                </Button>
              </HStack>
            </VStack>
          </>
        )}
      </VStack>
    </Card>
  );
}

function OnErrorForm({ model, routing, onClose }: { model: string; routing: ModelRouting; onClose: () => void }) {
  const setRouting = useSetModelRouting();
  const showToast = useToast();
  const [failover, setFailover] = useState(routing.failover);
  const [maxAttempts, setMaxAttempts] = useState<number | null>(routing.max_attempts);

  async function submit(e: React.FormEvent) {
    e.preventDefault();
    try {
      await setRouting.mutateAsync({ ...routing, failover, max_attempts: maxAttempts });
      showToast({ body: "Routing saved" });
      onClose();
    } catch (err) {
      showToast({ body: err instanceof Error ? err.message : "Failed", type: "error" });
    }
  }

  return (
    <form onSubmit={submit} noValidate aria-label={`On error for ${model}`}>
      <VStack gap={4}>
        <Switch
          label="Try the next backend"
          description="On a connection error, timeout, 429 or 5xx before anything has streamed, and on 401, 403 or 404, which mean a wrong credential or model name on that backend."
          value={failover}
          onChange={setFailover}
        />
        <NumberInput
          label="Maximum backends tried"
          description="Empty: every backend. Counts requests actually sent."
          value={maxAttempts}
          onChange={setMaxAttempts}
          hasClear
          min={1}
          isIntegerOnly
          isDisabled={!failover}
        />
        <FormActions onCancel={onClose} submitLabel="Save" isLoading={setRouting.isPending} />
      </VStack>
    </form>
  );
}

export default function Models() {
  const deployments = useDeployments();
  const routingRows = useModelRouting();
  const priceRows = usePrices();
  const prices = useMemo(
    () => new Map((priceRows.data ?? []).map((p) => [p.model_id, p])),
    [priceRows.data],
  );
  const update = useUpdateDeployment();
  const del = useDeleteDeployment();
  const showToast = useToast();
  const health = useRoutingHealth();
  const cooling = useMemo(
    () => new Map((health.data ?? []).map((c) => [c.deployment_id, c])),
    [health.data],
  );
  const providerRows = useProviders();
  const passthrough = useMemo(
    () =>
      new Set(
        (providerRows.data ?? [])
          .filter((p) => p.auth_mode === "oauth_passthrough")
          .map((p) => p.id),
      ),
    [providerRows.data],
  );

  // The search matches a model by its name or by anything about its backends,
  // then shows the whole card: a card with some backends hidden would describe
  // routing that is not what happens.
  const tools = useTableTools(
    deployments.data as Array<Deployment & Record<string, unknown>> | undefined,
    {
      search: (d) =>
        `${d.model_name} ${d.provider_name} ${d.upstream_name} ${d.catalog_model_id ?? ""}`,
      sort: false,
    },
  );
  const groups = useMemo(() => {
    const names = new Set((tools.rows ?? []).map((d) => d.model_name));
    return groupModels(
      (deployments.data ?? []).filter((d) => names.has(d.model_name)),
      prices,
    );
  }, [tools.rows, deployments.data, prices]);

  const [showForm, setShowForm] = useState(false);
  const [editing, setEditing] = useState<Deployment | null>(null);
  const [addTo, setAddTo] = useState("");
  const [deleting, setDeleting] = useState<Deployment | null>(null);
  const [onErrorFor, setOnErrorFor] = useState<string | null>(null);

  // Confirmed rather than applied on click: enabling starts sending real traffic
  // (and spend) to an upstream, disabling silently removes it from routing.
  const [toggling, setToggling] = useState<Deployment | null>(null);

  async function toggle(d: Deployment) {
    try {
      await update.mutateAsync({ id: d.id, enabled: !d.enabled });
      showToast({ body: d.enabled ? "Backend disabled" : "Backend enabled" });
    } catch (err) {
      showToast({
        body: err instanceof Error ? err.message : "Failed",
        type: "error",
      });
    }
  }

  async function saveWeight(d: Deployment, weight: number) {
    try {
      await update.mutateAsync({ id: d.id, weight });
      showToast({ body: "Weight saved" });
      return true;
    } catch (err) {
      showToast({ body: err instanceof Error ? err.message : "Failed", type: "error" });
      return false;
    }
  }

  const actions: RowActions = {
    prices,
    cooling,
    passthrough,
    onToggle: setToggling,
    onEdit: (d) => {
      setEditing(d);
      setAddTo("");
      setShowForm(true);
    },
    onDelete: setDeleting,
    onWeight: saveWeight,
  };

  const openAdd = (model: string) => {
    setEditing(null);
    setAddTo(model);
    setShowForm(true);
  };

  const addButton = (
    <Button
      label="Add model"
      variant="primary"
      icon={<Icon icon={IconPlus} size="sm" />}
      onClick={() => openAdd("")}
    />
  );

  const empty = !deployments.isLoading && !deployments.error && (deployments.data?.length ?? 0) === 0;

  return (
    <Page
      eyebrow="Routing"
      title="Models"
      description="Backends behind each model name. Priority splits them into tiers; the routing strategy orders the backends inside a tier. A failing backend is held out."
      action={
        <HStack gap={2} vAlign="center">
          <SearchBox
            value={tools.query}
            onChange={tools.setQuery}
            placeholder="Search models…"
          />
          {addButton}
        </HStack>
      }
    >
      {deployments.isLoading ? (
        <Card padding={0}>
          <Loading />
        </Card>
      ) : deployments.error ? (
        <Card padding={0}>
          <ErrorState
            error={deployments.error}
            onRetry={() => deployments.refetch()}
          />
        </Card>
      ) : empty ? (
        <Card padding={0}>
          <Empty
            title="No models yet"
            description="Expose a model name clients can call, backed by one of your providers."
            action={addButton}
          />
        </Card>
      ) : (
        <VStack gap={4}>
          {routingRows.error && (
            <Banner
              status="warning"
              title="Routing settings did not load"
              description="The strategies below show the defaults, not what is saved. Reload to try again."
            />
          )}
          {groups.length === 0 ? (
            <Card padding={0}>
              <Empty title="No matching models" description="No model, provider or upstream matches that search." />
            </Card>
          ) : (
            groups.map((g) => (
              <ModelCard
                key={g.name}
                group={g}
                routing={routingOf(g.name, routingRows.data)}
                routingLoaded={routingRows.data !== undefined}
                actions={actions}
                onAdd={openAdd}
                onOnError={setOnErrorFor}
              />
            ))
          )}
        </VStack>
      )}

      {showForm && (
        <FormDialog
          isOpen
          onClose={() => setShowForm(false)}
          title={editing ? "Edit model" : "Add model"}
          wide
        >
          <DeploymentForm
            editing={editing}
            initialModel={addTo}
            onClose={() => setShowForm(false)}
          />
        </FormDialog>
      )}

      {onErrorFor && (
        <FormDialog isOpen onClose={() => setOnErrorFor(null)} title={`On error for ${onErrorFor}`}>
          <OnErrorForm
            model={onErrorFor}
            routing={routingOf(onErrorFor, routingRows.data)}
            onClose={() => setOnErrorFor(null)}
          />
        </FormDialog>
      )}

      <Confirm
        target={toggling}
        title={toggling?.enabled ? "Disable backend" : "Enable backend"}
        description={
          toggling?.enabled
            ? `Disable "${toggling?.model_name}" on ${toggling?.provider_name}? It stops serving traffic and routing falls through to any lower-priority deployment for that alias.`
            : `Enable "${toggling?.model_name}" on ${toggling?.provider_name}? It starts serving traffic — and incurring spend — immediately.`
        }
        actionLabel={toggling?.enabled ? "Disable" : "Enable"}
        isLoading={update.isPending}
        onCancel={() => setToggling(null)}
        onConfirm={async () => {
          if (!toggling) return;
          await toggle(toggling);
          setToggling(null);
        }}
      />

      <Confirm
        target={deleting}
        title="Delete model backend"
        description={`Remove "${deleting?.model_name}" on ${deleting?.provider_name}? Clients calling that name lose this backend.`}
        isLoading={del.isPending}
        onCancel={() => setDeleting(null)}
        onConfirm={async () => {
          if (!deleting) return;
          try {
            await del.mutateAsync(deleting.id);
            showToast({ body: "Model backend deleted" });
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
