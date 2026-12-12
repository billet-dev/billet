// What the caches did for the jobs a person may see over a window, as the API counts it (#519
// phase 5): each cache's outcomes in the node's own words, how often a store was found warm, and
// each repository's warm and cold restores. A job a cache said nothing of is not counted, never as
// a miss. How much each cache holds is kept in the site's store, which the control plane does not
// read; `billet cache status` on a site host says what the store reports.
import { useState } from "react";
import { StyleSheet, Text, View } from "react-native";

import type { Api } from "../api/client";
import type { components } from "../api/schema";
import { grouped } from "../jobs/words";
import { Chips, colors, Hint, Loading, Refused, Screen, Title } from "../ui/kit";
import { useLoad } from "../ui/load";
import { radius, space, type } from "../ui/theme";

type Ask = <T>(call: Promise<{ data?: T; error?: unknown; response: Response }>) => Promise<T>;

export type JobCaches = components["schemas"]["api.JobCaches"];
export type CacheOutcomes = components["schemas"]["api.CacheOutcomes"];

const windowChoices = (["24h", "7d", "30d"] as const).map((w) => ({ value: w, title: w }));

// cacheNames is each cache in a person's words.
export const cacheNames: Record<string, string> = {
  image: "Docker images",
  actions: "Actions cache",
  sticky: "Sticky disks",
  git: "Git mirror",
  bazel: "Bazel",
  go: "Go build",
  npm: "npm",
};

// warmWords is how often a store was found warm, of the jobs whose cache found it warm or cold; a
// cache that recorded neither has no share, never a share of none.
export function warmWords(warm: number, cold: number): string {
  if (warm + cold === 0) {
    return "no warm or cold recorded";
  }

  return `${Math.round((warm / (warm + cold)) * 100)}% warm of ${grouped(warm + cold)} jobs`;
}

// outcomeWords is a cache's outcomes, the most common first, each with how many jobs.
export function outcomeWords(c: CacheOutcomes): string {
  const outcomes = c.outcomes ?? [];
  if (outcomes.length === 0) {
    return "nothing observed";
  }

  return outcomes.map((o) => `${o.outcome} ${grouped(o.jobs)}`).join(" · ");
}

function Share({ warm, cold }: { warm: number; cold: number }) {
  const total = warm + cold;

  return (
    <View style={styles.track} aria-hidden>
      {total > 0 ? <View style={[styles.fill, { width: `${Math.round((warm / total) * 100)}%` }]} /> : null}
    </View>
  );
}

export function CachesView({ caches }: { caches: JobCaches }) {
  const kinds = caches.caches ?? [];
  const repos = caches.repositories ?? [];

  if (caches.jobs === 0) {
    return (
      <Text style={styles.muted}>
        {caches.partial ? "No job you may see is in the part of this window read; the jobs you may see in it are more than one read takes, so their oldest were left out." : "No job you may see started in this window."}
      </Text>
    );
  }

  return (
    <View style={styles.body}>
      <Text style={styles.muted}>
        {`${grouped(caches.jobs)} jobs${caches.partial ? " · the jobs you may see in it are more than one read takes, so their oldest are left out" : ""}`}
      </Text>
      <View style={styles.cards}>
        {kinds.map((c) => (
          <View key={c.cache} style={styles.card} role="group" aria-label={cacheNames[c.cache] ?? c.cache}>
            <Text style={styles.cardTitle}>{cacheNames[c.cache] ?? c.cache}</Text>
            {c.cache === "actions" ? (
              <Text style={styles.figure}>{`${grouped(c.observed)} jobs observed`}</Text>
            ) : (
              <>
                <Text style={styles.figure}>{warmWords(c.warm, c.cold)}</Text>
                {c.warm + c.cold > 0 ? <Share warm={c.warm} cold={c.cold} /> : null}
              </>
            )}
            <Text style={styles.muted}>{outcomeWords(c)}</Text>
          </View>
        ))}
      </View>

      <View style={styles.sectionHead}>
        <Text style={styles.section}>By repository</Text>
        <Hint about="repositories">The repositories with the most jobs in the window, at most twenty, and how often each cache found their store warm.</Hint>
      </View>
      <View style={styles.table} role="table">
        {repos.map((r) => (
          <View key={r.repository} style={styles.row} role="row">
            <Text style={styles.repo} role="rowheader">
              {r.repository}
            </Text>
            <Text style={styles.jobs} role="cell">
              {`${grouped(r.jobs)} jobs`}
            </Text>
            <Text style={styles.cell} role="cell">
              {(r.caches ?? []).length === 0
                ? "no warm or cold recorded"
                : (r.caches ?? []).map((c) => `${cacheNames[c.cache] ?? c.cache} ${warmWords(c.warm, c.cold)}`).join(" · ")}
            </Text>
          </View>
        ))}
      </View>
      <Text style={styles.muted}>How much each cache holds is kept in the site's store, which the control plane does not read; `billet cache status` on a site host says what the store reports.</Text>
    </View>
  );
}

export function CachesScreen({ api, ask }: { api: Api; ask: Ask }) {
  const [window, setWindow] = useState("7d");
  const [caches, reload] = useLoad(() => ask(api.GET("/api/v1/jobs/caches", { params: { query: { window } } })), [window]);

  return (
    <Screen>
      <Title>Caches</Title>
      <Chips label="Window" options={windowChoices} chosen={window} onChoose={setWindow} />
      {caches.state === "loading" ? <Loading /> : null}
      {caches.state === "refused" ? <Refused refusal={caches.refusal} retry={reload} /> : null}
      {caches.state === "ok" ? <CachesView caches={caches.value} /> : null}
    </Screen>
  );
}

const styles = StyleSheet.create({
  body: { gap: space.l },
  cards: { flexDirection: "row", flexWrap: "wrap", gap: space.m },
  card: {
    flexGrow: 1,
    flexBasis: 220,
    padding: space.m,
    borderRadius: radius,
    borderWidth: 1,
    borderColor: colors.line,
    backgroundColor: colors.panel,
    gap: 6,
  },
  cardTitle: { fontSize: type.body, fontWeight: "600", color: colors.text },
  figure: { fontSize: type.body, fontFamily: type.mono, color: colors.text },
  track: { height: 6, borderRadius: 3, backgroundColor: colors.line, overflow: "hidden" },
  fill: { height: "100%", borderRadius: 3, backgroundColor: colors.ok },
  sectionHead: { flexDirection: "row", alignItems: "center", gap: space.s },
  section: { fontSize: type.lead, fontWeight: "600", color: colors.text },
  table: { borderWidth: 1, borderColor: colors.line, borderRadius: radius, overflow: "hidden" },
  row: {
    flexDirection: "row",
    flexWrap: "wrap",
    gap: space.m,
    paddingVertical: space.s,
    paddingHorizontal: space.m,
    borderBottomWidth: 1,
    borderBottomColor: colors.line,
  },
  repo: { fontSize: type.body, fontFamily: type.mono, color: colors.text, flexBasis: 240 },
  jobs: { fontSize: type.body, fontFamily: type.mono, color: colors.muted, flexBasis: 80 },
  cell: { fontSize: type.body, color: colors.muted, flex: 1, minWidth: 200 },
  muted: { fontSize: type.small, color: colors.muted },
});
