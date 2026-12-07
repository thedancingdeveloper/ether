import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { toast } from "@braedonsaunders/appkit-ui";
import { MemoryRouter, Route, Routes } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";
import Activity from "../pages/activity/Activity";
import { calls, renderApp } from "./harness";

const WAIT = { timeout: 5000 };

function renderActivity(path = "/activity/library") {
  return render(
    <MemoryRouter initialEntries={[path]}>
      <Routes>
        <Route path="/activity/:tab?" element={<Activity />} />
      </Routes>
    </MemoryRouter>,
  );
}

function mockActivityFetch(
  payload: Record<string, unknown>,
  onRequest?: (url: string, init?: RequestInit) => Response | void,
) {
  const seen: { url: string; method: string; body?: unknown }[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = (init?.method ?? "GET").toUpperCase();
      const body = typeof init?.body === "string" && init.body ? JSON.parse(init.body) : undefined;
      seen.push({ url, method, body });
      const custom = onRequest?.(url, init);
      if (custom) return custom;
      if (url.includes("/library/activity")) {
        return new Response(JSON.stringify(payload), { status: 200 });
      }
      if (url.endsWith("/cluster/")) {
        return new Response(JSON.stringify({ mode: "solo" }), { status: 200 });
      }
      if (url.endsWith("/status/sessions")) {
        return new Response(JSON.stringify({ value: [] }), { status: 200 });
      }
      if (url.endsWith("/status/hwaccel")) {
        return new Response(JSON.stringify({ value: {} }), { status: 200 });
      }
      if (url.endsWith("/users")) {
        return new Response(JSON.stringify({ users: [] }), { status: 200 });
      }
      return new Response(JSON.stringify({ ok: true }), { status: 200 });
    }),
  );
  return seen;
}

describe("Activity › Library validation queue & indexer budgets", () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it("renders validation queue jobs, per-indexer daily budgets with reserve, and decayed releases", async () => {
    const nowSec = Math.floor(Date.now() / 1000);
    const seen = mockActivityFetch({
      queue: [
        {
          id: 1,
          catalog_key: 101,
          season: 0,
          episode: 0,
          reason: "initial",
          state: "running",
          attempts: 1,
          not_before: 0,
          created_at: nowSec - 120,
          updated_at: nowSec - 10,
        },
        {
          id: 2,
          catalog_key: 204,
          season: 2,
          episode: 5,
          reason: "aired",
          state: "queued",
          attempts: 0,
          not_before: 0,
          created_at: nowSec - 60,
          updated_at: nowSec - 60,
        },
        {
          id: 3,
          catalog_key: 309,
          season: 1,
          episode: 3,
          reason: "decay_replace",
          state: "failed",
          attempts: 3,
          last_error: "insufficient PAR2 recovery blocks",
          not_before: 0,
          created_at: nowSec - 600,
          updated_at: nowSec - 300,
        },
      ],
      queue_counts: { queued: 1, running: 1, failed: 1, done: 4 },
      budgets: [
        {
          indexer: "NZBgeek",
          day_utc: "2026-11-30",
          daily_cap: 100,
          background_limit: 75,
          background_calls: 42,
          interactive_calls: 6,
          background_remaining: 33,
          interactive_reserve: 0.25,
        },
        {
          indexer: "DrunkenSlug",
          day_utc: "2026-11-30",
          daily_cap: 50,
          background_limit: 38,
          background_calls: 38,
          interactive_calls: 2,
          background_remaining: 0,
          interactive_reserve: 0.24,
        },
      ],
      decayed: [
        {
          id: 11,
          catalog_key: 550,
          season: 0,
          episode: 0,
          release_id: "rel-decayed-1",
          release_title: "Dune.Part.Two.2024.2160p.WEB-DL-GRP",
          indexer: "NZBgeek",
          quality_profile: "4K",
          size_bytes: 18_253_611_008,
          nzb_blob_key: "nzb/rel-decayed-1",
          status: "decayed",
          par2_repairable: true,
          checked_at: nowSec - 3600,
          next_check_at: 0,
          check_stage: 2,
        },
      ],
      failed: [],
      failed_jobs: [],
    });

    renderActivity("/activity/library");

    expect(await screen.findByText("Validation queue", {}, WAIT)).toBeInTheDocument();
    expect(screen.getByText("#101")).toBeInTheDocument();
    expect(screen.getByText("#204 · S02E05")).toBeInTheDocument();
    expect(screen.getByText("#309 · S01E03")).toBeInTheDocument();
    expect(screen.getByText("insufficient PAR2 recovery blocks")).toBeInTheDocument();

    // Indexer daily budgets + interactive reserve
    const budgetsPanel = screen.getByText("Indexer daily budgets").closest("section")!;
    expect(within(budgetsPanel).getByText("NZBgeek")).toBeInTheDocument();
    expect(within(budgetsPanel).getByText("48 / 100 calls")).toBeInTheDocument();
    expect(within(budgetsPanel).getByText("Background: 42 / 75 (33 left)")).toBeInTheDocument();
    expect(
      within(budgetsPanel).getByText("Interactive: 6 · Reserve: 25% (25 calls)"),
    ).toBeInTheDocument();
    expect(within(budgetsPanel).getByText("DrunkenSlug")).toBeInTheDocument();
    expect(within(budgetsPanel).getByText("Cap reached")).toBeInTheDocument();

    // Decayed releases needing attention
    expect(screen.getByText("Dune.Part.Two.2024.2160p.WEB-DL-GRP")).toBeInTheDocument();
    expect(screen.getByText("Decayed")).toBeInTheDocument();
    expect(screen.getByText("PAR2")).toBeInTheDocument();

    // Filtering by queue state passes ?state=failed to GET /api/library/activity
    const filterGroup = screen.getByRole("radiogroup", { name: "Queue state" });
    fireEvent.click(within(filterGroup).getByRole("radio", { name: "Failed" }));
    await waitFor(
      () =>
        expect(seen.some((c) => c.url.endsWith("/ether/api/library/activity?state=failed"))).toBe(
          true,
        ),
      WAIT,
    );
  });

  it("shows the true queue total and pages with offset instead of rendering every row", async () => {
    const nowSec = Math.floor(Date.now() / 1000);
    const row = (id: number) => ({
      id,
      catalog_key: 9000 + id,
      season: 0,
      episode: 0,
      reason: "manual",
      state: "queued",
      attempts: 0,
      not_before: 0,
      created_at: nowSec,
      updated_at: nowSec,
    });
    const seen = mockActivityFetch({
      queue: [row(1), row(2)],
      queue_counts: { queued: 38426, running: 0, failed: 0, done: 0 },
      queue_total: 38426,
      queue_limit: 2,
      queue_offset: 0,
      queue_has_more: true,
      budgets: [],
      decayed: [],
      failed: [],
      failed_jobs: [],
    });
    renderActivity();

    expect(await screen.findByText("Showing 2 of 38,426", undefined, WAIT)).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Next" }));
    await waitFor(
      () =>
        expect(seen.some((c) => c.url.endsWith("/ether/api/library/activity?offset=2"))).toBe(true),
      WAIT,
    );
  });

  it("triggers re-verify and blocklist replacement actions on decayed releases", async () => {
    const nowSec = Math.floor(Date.now() / 1000);
    const seen = mockActivityFetch(
      {
        queue: [],
        queue_counts: { queued: 0, running: 0, failed: 0, done: 0 },
        budgets: [],
        decayed: [
          {
            id: 12,
            catalog_key: 777,
            season: 1,
            episode: 4,
            release_id: "rel-777",
            release_title: "Severance.S01E04.2160p.WEB-DL-GRP",
            indexer: "NZBgeek",
            quality_profile: "4K",
            size_bytes: 5_000_000_000,
            nzb_blob_key: "nzb/rel-777",
            status: "decayed",
            par2_repairable: false,
            checked_at: nowSec - 1800,
            next_check_at: 0,
            check_stage: 1,
          },
        ],
        failed: [],
        failed_jobs: [],
      },
      (url, init) => {
        if (url.endsWith("/library/monitors/777/reverify") && init?.method === "POST") {
          return new Response(JSON.stringify({ playable: true, release: {} }), { status: 200 });
        }
        if (url.endsWith("/library/monitors/777/blocklist") && init?.method === "POST") {
          return new Response(
            JSON.stringify({
              blocklisted_release_id: "rel-777",
              reason: "manual blocklist",
              release: {},
              queued: {},
              created: true,
            }),
            { status: 200 },
          );
        }
      },
    );

    renderActivity("/activity/library");
    expect(
      await screen.findByText("Severance.S01E04.2160p.WEB-DL-GRP", {}, WAIT),
    ).toBeInTheDocument();

    fireEvent.click(screen.getByRole("button", { name: "Re-verify" }));
    await waitFor(
      () =>
        expect(
          seen.find((c) => c.method === "POST" && c.url.endsWith("/library/monitors/777/reverify")),
        ).toMatchObject({
          body: {
            season: 1,
            episode: 4,
            quality_profile: "4K",
            release_id: "rel-777",
          },
        }),
      WAIT,
    );

    fireEvent.click(screen.getByRole("button", { name: "Replace" }));
    await waitFor(
      () =>
        expect(
          seen.find(
            (c) => c.method === "POST" && c.url.endsWith("/library/monitors/777/blocklist"),
          ),
        ).toMatchObject({
          body: {
            season: 1,
            episode: 4,
            quality_profile: "4K",
            release_id: "rel-777",
          },
        }),
      WAIT,
    );
  });

  it("requeues failed and deferred jobs from Retry failed and refreshes the view", async () => {
    let requeued = false;
    const payload = (failed: number, deferred: number) => ({
      queue: [],
      queue_counts: { queued: 0, running: 0, failed, done: 0 },
      queue_deferred: deferred,
      budgets: [],
      decayed: [],
      failed: [],
      failed_jobs: [],
    });
    const seen = mockActivityFetch(payload(3, 2), (url, init) => {
      if (url.endsWith("/library/queue/requeue") && init?.method === "POST") {
        requeued = true;
        return new Response(JSON.stringify({ requeued: 5 }), { status: 200 });
      }
      if (url.includes("/library/activity") && requeued) {
        return new Response(JSON.stringify(payload(0, 0)), { status: 200 });
      }
    });

    const success = vi.spyOn(toast, "success");
    renderActivity("/activity/library");
    const button = await screen.findByRole("button", { name: "Retry failed" }, WAIT);
    await waitFor(() => expect(button).toBeEnabled(), WAIT);
    const activityCallsBefore = seen.filter((c) => c.url.includes("/library/activity")).length;

    fireEvent.click(button);
    await waitFor(
      () =>
        expect(
          seen.find(
            (c) => c.method === "POST" && c.url.endsWith("/ether/api/library/queue/requeue"),
          ),
        ).toMatchObject({ body: { scope: "all" } }),
      WAIT,
    );
    await waitFor(() => expect(success).toHaveBeenCalledWith("5 jobs requeued"), WAIT);
    await waitFor(() => {
      expect(seen.filter((c) => c.url.includes("/library/activity")).length).toBeGreaterThan(
        activityCallsBefore,
      );
      expect(screen.getByRole("button", { name: "Retry failed" })).toBeDisabled();
    }, WAIT);
  });

  it("disables Retry failed when no jobs are failed or deferred", async () => {
    mockActivityFetch({
      queue: [],
      queue_counts: { queued: 4, running: 1, failed: 0, done: 2 },
      queue_deferred: 0,
      budgets: [],
      decayed: [],
      failed: [],
      failed_jobs: [],
    });
    renderActivity("/activity/library");
    const button = await screen.findByRole("button", { name: "Retry failed" }, WAIT);
    expect(button).toBeDisabled();
  });

  it("hotlinks every queue row and release needing attention to its library monitor", async () => {
    const nowSec = Math.floor(Date.now() / 1000);
    const base = {
      reason: "initial",
      attempts: 0,
      not_before: 0,
      created_at: nowSec,
      updated_at: nowSec,
    };
    mockActivityFetch({
      queue: [
        {
          ...base,
          id: 1,
          catalog_key: 101,
          season: 0,
          episode: 0,
          state: "queued",
          title: "Dune",
          year: 2021,
        },
        { ...base, id: 2, catalog_key: 204, season: 2, episode: 5, state: "queued" },
        { ...base, id: 3, catalog_key: 310, season: 3, episode: 0, state: "failed" },
      ],
      queue_counts: { queued: 2, failed: 1 },
      budgets: [],
      decayed: [
        {
          id: 11,
          catalog_key: 550,
          season: 0,
          episode: 0,
          release_id: "rel-1",
          release_title: "Dune.Part.Two.2024.2160p",
          quality_profile: "4K",
          size_bytes: 1,
          nzb_blob_key: "nzb/rel-1",
          status: "decayed",
          par2_repairable: false,
          checked_at: nowSec,
          next_check_at: 0,
          check_stage: 1,
        },
      ],
      failed: [
        {
          id: 12,
          catalog_key: 660,
          season: 1,
          episode: 4,
          release_id: "rel-2",
          release_title: "Show.S01E04.1080p",
          quality_profile: "1080p",
          size_bytes: 1,
          nzb_blob_key: "nzb/rel-2",
          status: "failed",
          par2_repairable: false,
          checked_at: nowSec,
          next_check_at: 0,
          check_stage: 1,
        },
      ],
      failed_jobs: [],
    });

    renderActivity("/activity/library");

    await screen.findByText("Validation queue", {}, WAIT);
    const href = (name: string) => screen.getByRole("link", { name }).getAttribute("href");
    // Movies and unknown media types use the combined view; seasons go to Shows.
    expect(href("Open Dune (2021) in Library")).toBe("/libraries/all?key=101");
    expect(href("Open #204 · S02E05 in Library")).toBe(
      "/libraries/shows?key=204&season=2&episode=5",
    );
    expect(href("Open #310 · S03E00 in Library")).toBe("/libraries/shows?key=310&season=3");
    expect(href("Open #550 in Library")).toBe("/libraries/all?key=550");
    expect(href("Open #660 · S01E04 in Library")).toBe(
      "/libraries/shows?key=660&season=1&episode=4",
    );
  });

  it("shows clean empty states when queue, budgets, and decayed lists are empty", async () => {
    mockActivityFetch({
      queue: [],
      queue_counts: { queued: 0, running: 0, failed: 0, done: 0 },
      budgets: [],
      decayed: [],
      failed: [],
      failed_jobs: [],
    });

    renderActivity("/activity/library");

    expect(await screen.findByText("No validation jobs", {}, WAIT)).toBeInTheDocument();
    expect(screen.getByText("No indexer budgets yet")).toBeInTheDocument();
    expect(screen.getByText("All validated releases are healthy")).toBeInTheDocument();
  });
});

describe("Settings › Expose TMDB Discover in Plex toggle", () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it("defaults off and persists plex.exposeTmdbDiscover from Integrations › TMDB", async () => {
    const { fake } = renderApp("/services/tmdb");
    const toggle = (await screen.findByLabelText(
      "Expose TMDB Discover in Plex",
      {},
      WAIT,
    )) as HTMLInputElement;
    expect(toggle).not.toBeChecked();

    fireEvent.click(toggle);
    expect(toggle).toBeChecked();

    const saveBtn = await screen.findByRole("button", { name: /Save changes/ }, WAIT);
    fireEvent.click(saveBtn);

    await waitFor(() => expect(calls(fake, "PUT", "/config/plex")).toHaveLength(1), WAIT);
    expect(calls(fake, "PUT", "/config/plex")[0]!.body).toEqual({ exposeTmdbDiscover: true });
    expect(fake.state.config.plex.exposeTmdbDiscover).toBe(true);
  });

  it("reflects saved true state and persists turning off from Apps › Plex › Account", async () => {
    const { fake } = renderApp("/apps/plex/account", {}, (f) => {
      f.state.config.plex.exposeTmdbDiscover = true;
    });
    const toggle = (await screen.findByLabelText(
      "Expose TMDB Discover in Plex",
      {},
      WAIT,
    )) as HTMLInputElement;
    expect(toggle).toBeChecked();

    fireEvent.click(toggle);
    expect(toggle).not.toBeChecked();

    const saveBtn = await screen.findByRole("button", { name: /Save changes/ }, WAIT);
    fireEvent.click(saveBtn);

    await waitFor(() => expect(calls(fake, "PUT", "/config/plex")).toHaveLength(1), WAIT);
    expect(calls(fake, "PUT", "/config/plex")[0]!.body).toEqual({ exposeTmdbDiscover: false });
    expect(fake.state.config.plex.exposeTmdbDiscover).toBe(false);
  });
});
