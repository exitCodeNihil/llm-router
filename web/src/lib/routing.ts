import type { Deployment, ModelRouting, RoutingStrategy } from "./types";

/** What a model without a routing row does: today's behaviour. */
export function routingOf(model: string, rows: ModelRouting[] | undefined): ModelRouting {
  return (
    rows?.find((r) => r.model_name === model) ?? {
      model_name: model,
      strategy: "cheapest",
      failover: true,
      max_attempts: null,
    }
  );
}

export const STRATEGIES: { value: RoutingStrategy; label: string; help: string }[] = [
  {
    value: "cheapest",
    label: "Cheapest first",
    help: "Lowest list price first. The others are only used when it fails.",
  },
  {
    value: "weighted",
    label: "Weighted",
    help: "Splits requests by weight inside a tier. Spreading requests can lower provider prompt-cache hits.",
  },
  {
    value: "least_busy",
    label: "Least busy",
    help: "Sends each request to the backend with the fewest requests in flight on that gateway. Spreading requests can lower provider prompt-cache hits.",
  },
  {
    value: "fastest",
    label: "Fastest",
    help: "Prefers the backend that has been starting its responses soonest, measured by each gateway.",
  },
];

/** A backend's share of its tier under Weighted, as text; null when it only serves as a fallback. */
export function shareLabel(tier: Deployment[], d: Deployment): string | null {
  const total = tier.reduce((n, x) => n + x.weight, 0);
  if (d.weight <= 0 || total <= 0) return null;
  const pct = Math.round((d.weight / total) * 100);
  return pct < 1 ? "<1%" : `${pct}%`;
}

/** Provider name per backend; the upstream is added only where two backends of a model share a provider name. */
export function backendNames(backends: Deployment[]): Map<string, string> {
  const count = new Map<string, number>();
  for (const d of backends) count.set(d.provider_name, (count.get(d.provider_name) ?? 0) + 1);
  return new Map(
    backends.map((d) => {
      const shared = (count.get(d.provider_name) ?? 0) > 1;
      return [d.id, shared ? `${d.provider_name} (${d.upstream_name})` : d.provider_name];
    }),
  );
}

function andList(names: string[]): string {
  return names.length < 2 ? names.join("") : `${names.slice(0, -1).join(", ")} and ${names[names.length - 1]}`;
}

function orList(names: string[]): string {
  return names.length < 2 ? names.join("") : `${names.slice(0, -1).join(", ")} or ${names[names.length - 1]}`;
}

function ifFail(n: number): string {
  return n === 1 ? "If it fails" : n === 2 ? "If both fail" : `If all ${n} fail`;
}

/** How a tier after the first reads in the fallback list: one item per step, in the order they are tried. */
function fallbackItems(tier: Deployment[], strategy: RoutingStrategy, name: (d: Deployment) => string): string[] {
  if (tier.length < 2 || strategy === "cheapest") return tier.map(name);
  if (strategy === "weighted") {
    const live = tier.filter((d) => d.weight > 0);
    if (live.length === 0) return tier.map(name);
    const head = live.length > 1 ? `${orList(live.map(name))} by weight` : name(live[0]);
    return [head, ...tier.filter((d) => d.weight <= 0).map(name)];
  }
  return [`whichever of ${andList(tier.map(name))} is ${strategy === "fastest" ? "faster" : "less busy"}`];
}

/**
 * One plain sentence for a model's settings. `tiers` holds the enabled
 * backends only, tier by tier, each in base order. Empty when there is
 * nothing to fall back to.
 */
export function routingSummary(tiers: Deployment[][], routing: ModelRouting): string {
  if (tiers.flat().length < 2) return "";
  const names = backendNames(tiers.flat());
  const name = (d: Deployment) => names.get(d.id) ?? d.provider_name;
  const [first, ...later] = tiers;
  const live = routing.strategy === "weighted" ? first.filter((d) => d.weight > 0) : [];

  let primary: Deployment[];
  let lead: string;
  let rest: string[];
  if (routing.strategy === "weighted" && live.length > 1) {
    primary = live;
    lead = `${live.map((d) => `${shareLabel(first, d)} ${name(d)}`).join(", ")}.`;
    rest = first.filter((d) => d.weight <= 0).map(name);
  } else if ((routing.strategy === "least_busy" || routing.strategy === "fastest") && first.length > 1) {
    primary = first;
    lead = `Whichever of ${andList(first.map(name))} ${
      routing.strategy === "fastest" ? "has been responding fastest" : "has fewer requests in flight"
    }.`;
    rest = [];
  } else {
    // Cheapest, or a strategy with nothing to choose between: the first backend leads.
    const head = live[0] ?? first[0];
    primary = [head];
    lead = `${name(head)} first.`;
    rest = first.filter((d) => d !== head).map(name);
  }
  rest = [...rest, ...later.flatMap((t) => fallbackItems(t, routing.strategy, name))];

  if (!routing.failover) return `${lead} No failover: an error from the first backend is returned.`;
  const out = [lead];
  if (rest.length) out.push(`${ifFail(primary.length)}: ${rest.join(", then ")}.`);
  if (routing.max_attempts != null && routing.max_attempts > 0) {
    const n = routing.max_attempts;
    out.push(`At most ${n} ${n === 1 ? "backend is" : "backends are"} tried per request.`);
  }
  return out.join(" ");
}

/** The "On error" line under the summary. */
export function onErrorLine(routing: ModelRouting): string {
  if (!routing.failover) return "On error: return the error (no failover)";
  const capped = routing.max_attempts != null && routing.max_attempts > 0;
  const cap = capped ? `, at most ${routing.max_attempts} backend${routing.max_attempts === 1 ? "" : "s"}` : "";
  return `On error: try the next backend (429, 5xx, timeout, 401, 403, 404)${cap}`;
}
