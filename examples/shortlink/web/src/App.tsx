import { type FormEvent, useEffect, useState } from "react";
import type { ClickEvent, LinkItem } from "../generated/index";
import {
  ensureDemoSession,
  useDurableJob,
  useLiveConnectionState,
  useMutation,
  useQuery,
  useSyncClient,
} from "./sync";

function QrBadge({ slug }: { slug: string }) {
  const qr = useQuery("qrSvg", { slug });
  const [src, setSrc] = useState<string | null>(null);

  useEffect(() => {
    if (!qr.data) {
      setSrc(null);
      return;
    }
    const blob = new Blob([new Uint8Array(qr.data)], { type: "image/svg+xml" });
    const objectUrl = URL.createObjectURL(blob);
    setSrc(objectUrl);
    return () => URL.revokeObjectURL(objectUrl);
  }, [qr.data]);

  if (!src) return null;
  return <img className="qr-img" src={src} alt={`QR code for ${slug}`} />;
}

export default function App() {
  const sync = useSyncClient();
  const liveState = useLiveConnectionState();
  const linksQuery = useQuery("listLinks", {});
  const statsQuery = useQuery("getStats", {});

  const [clicks, setClicks] = useState<readonly ClickEvent[]>([]);
  const [targetUrl, setTargetUrl] = useState("https://example.com/docs/getting-started");
  const [customSlug, setCustomSlug] = useState("");
  const [error, setError] = useState("");
  const [copiedSlug, setCopiedSlug] = useState<string | null>(null);

  const enrichLink = useMutation("enrichLink");
  const enrichJob = useDurableJob(enrichLink.executionId, {
    invalidateEntitiesOnComplete: ["links"],
  });

  const createLink = useMutation("createLink", {
    onSuccess: (created) => {
      setCustomSlug("");
      setError("");
      // Track background durable metadata enrichment with live progress via LiveHub.
      void enrichLink.mutate({
        slug: created.slug,
        targetUrl: created.targetUrl,
        createdBy: "demo",
      });
    },
    onError: (err) => {
      setError(err instanceof Error ? err.message : "Failed to create short link.");
    },
  });

  const deleteLink = useMutation("deleteLink", {
    onError: (err) => {
      setError(err instanceof Error ? err.message : "Failed to delete short link.");
    },
  });

  useEffect(() => {
    void ensureDemoSession();
  }, []);

  useEffect(() => {
    const controller = new AbortController();
    async function subscribe() {
      try {
        const reply = await sync.client.liveClicks({}, { signal: controller.signal });
        if (reply.kind !== "result") return;
        for await (const event of reply.events) {
          if (controller.signal.aborted) break;
          setClicks((prev) => {
            if (prev.some((item) => item.clickId === event.data.clickId)) return prev;
            return [event.data, ...prev].slice(0, 25);
          });
          sync.invalidateEntities(["links", "stats"]);
        }
      } catch {
        // Ignore stream cancellation when unmounting.
      }
    }
    void subscribe();
    return () => controller.abort();
  }, [sync]);

  async function handleCreate(event: FormEvent) {
    event.preventDefault();
    setError("");
    const slug = customSlug.trim();
    const reply = await createLink.mutate({
      targetUrl: targetUrl.trim(),
      ...(slug ? { customSlug: slug } : {}),
    });
    if (reply.kind !== "result") {
      setError(reply.problem.message);
    }
  }

  async function handleDelete(item: LinkItem) {
    setError("");
    const reply = await deleteLink.mutate(
      { slug: item.slug },
      {
        optimisticUpdate: (cache) => {
          cache.updateQueryData("listLinks", {}, (cur) =>
            cur ? { items: cur.items.filter((row) => row.slug !== item.slug) } : cur,
          );
        },
      },
    );
    if (reply.kind !== "result") {
      setError(reply.problem.message);
    }
  }

  function handleEnrich(item: LinkItem) {
    void enrichLink.mutate({
      slug: item.slug,
      targetUrl: item.targetUrl,
      createdBy: "demo",
    });
  }

  function handleCopy(slug: string) {
    const shortHref = `${window.location.origin}/api/r/${slug}`;
    void navigator.clipboard?.writeText(shortHref);
    setCopiedSlug(slug);
    setTimeout(() => setCopiedSlug((cur) => (cur === slug ? null : cur)), 1500);
  }

  const links = linksQuery.data?.items ?? [];
  const stats = statsQuery.data ?? null;

  return (
    <main className="page">
      <header className="header">
        <div>
          <h1>Shortlink</h1>
          <p className="subtitle">
            Polyglot URL shortener — Go, Rust, TypeScript, and Python behind one reactive SyncClient
          </p>
        </div>
        <div className="badges">
          <span className={`badge live live-${liveState}`}>
            <span className="dot" />
            Sync: {liveState}
          </span>
          <span className="badge">Go · Links &amp; PG</span>
          <span className="badge">Rust · Guard &amp; QR</span>
          <span className="badge">TS · Durable &amp; SSE</span>
          <span className="badge">Python · Stats &amp; Schedule</span>
        </div>
      </header>

      <section className="stats" aria-label="Analytics summary">
        <div className="stat-card">
          <div className="stat-label">Total Links</div>
          <div className="stat-value">{stats ? stats.totalLinks.toString() : "—"}</div>
        </div>
        <div className="stat-card">
          <div className="stat-label">Total Clicks</div>
          <div className="stat-value">{stats ? stats.totalClicks.toString() : "—"}</div>
        </div>
        <div className="stat-card">
          <div className="stat-label">Avg Clicks / Link</div>
          <div className="stat-value">{stats ? stats.avgClicksPerLink : "—"}</div>
        </div>
        <div className="stat-card">
          <div className="stat-label">Top Link</div>
          <div className="stat-value">{stats?.topSlug ?? "—"}</div>
          {stats?.lastRollupAt && (
            <div className="stat-sub">Rollup: {new Date(stats.lastRollupAt).toLocaleTimeString()}</div>
          )}
        </div>
      </section>

      <section className="card">
        <form className="form" onSubmit={(e) => void handleCreate(e)}>
          <input
            type="url"
            required
            placeholder="https://example.com/some/long/path"
            value={targetUrl}
            onChange={(e) => setTargetUrl(e.target.value)}
            aria-label="Target URL"
          />
          <input
            type="text"
            placeholder="Custom slug (optional)"
            value={customSlug}
            onChange={(e) => setCustomSlug(e.target.value)}
            aria-label="Custom slug"
          />
          <button type="submit" disabled={createLink.isPending}>
            {createLink.isPending ? "Shortening..." : "Shorten"}
          </button>
        </form>
        {enrichJob.executionId && (
          <div className="job-pill" role="status">
            Enrichment job <code>{enrichJob.executionId.slice(0, 8)}</code>: {enrichJob.status}
            {enrichJob.stage ? ` (${enrichJob.stage})` : ""}
            {enrichJob.progress > 0 ? ` · ${Math.round(enrichJob.progress * 100)}%` : ""}
          </div>
        )}
        {error && (
          <p className="error" role="alert">
            {error}
          </p>
        )}
      </section>

      <div className="grid">
        <section className="card">
          <h2 className="section-title">
            <span>Links</span>
            <button
              type="button"
              className="ghost"
              onClick={() => sync.invalidateEntities(["links", "stats"])}
            >
              {linksQuery.isFetching || statsQuery.isFetching ? "Syncing..." : "Refresh"}
            </button>
          </h2>
          {linksQuery.isLoading ? (
            <p className="empty">Loading links...</p>
          ) : links.length === 0 ? (
            <p className="empty">No links yet. Create one above to see every worker in action.</p>
          ) : (
            <div className="link-list">
              {links.map((item) => {
                const href = `/api/r/${item.slug}`;
                return (
                  <article className="link-row" key={item.slug}>
                    <div className="link-info">
                      <a className="short-url" href={href} target="_blank" rel="noreferrer">
                        {href}
                      </a>
                      <div className="link-title">{item.title ?? "Enriching metadata..."}</div>
                      <div className="link-target">{item.targetUrl}</div>
                      <div className="link-meta">
                        <span>{item.clicks.toString()} clicks</span>
                        <span>{item.host}</span>
                        {item.enrichedAt && <span>enriched</span>}
                      </div>
                    </div>
                    <div className="link-actions">
                      <QrBadge slug={item.slug} />
                      <div>
                        <button
                          type="button"
                          className="ghost"
                          onClick={() => handleEnrich(item)}
                        >
                          Enrich
                        </button>{" "}
                        <button
                          type="button"
                          className="ghost"
                          onClick={() => handleCopy(item.slug)}
                        >
                          {copiedSlug === item.slug ? "Copied" : "Copy"}
                        </button>{" "}
                        <button
                          type="button"
                          className="ghost danger"
                          onClick={() => void handleDelete(item)}
                        >
                          Delete
                        </button>
                      </div>
                    </div>
                  </article>
                );
              })}
            </div>
          )}
        </section>

        <section className="card">
          <h2 className="section-title">
            <span>
              <span className="dot" />
              Live Clicks (SSE)
            </span>
          </h2>
          {clicks.length === 0 ? (
            <p className="empty">Click any short link to watch events stream in real time.</p>
          ) : (
            <div className="feed">
              {clicks.map((ev) => (
                <div className="feed-item" key={ev.clickId}>
                  <span className="feed-slug">/r/{ev.slug}</span> → {ev.targetUrl}
                  <div className="feed-time">
                    {new Date(ev.clickedAt).toLocaleTimeString()} · {ev.clickId}
                  </div>
                </div>
              ))}
            </div>
          )}
        </section>
      </div>
    </main>
  );
}
