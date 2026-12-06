import { confirmDialog } from "@braedonsaunders/appkit-ui";
import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { TitleDetail } from "../../lib/contract";
import { calls } from "../../test/harness";
import { renderAppWith } from "../../test/routes";
import type {
  InteractiveSearchTarget,
  LibraryEpisodeMonitor,
  LibraryMonitor,
  LibraryMonitorDetailResponse,
  LibraryValidatedRelease,
} from "./libraryMonitorsApi";
import { LibraryMonitorList, parseLibraryDeepLink } from "./LibraryMonitorList";
import { MonitorDetailDrawer } from "./MonitorDetailDrawer";

vi.mock("@braedonsaunders/appkit-ui", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@braedonsaunders/appkit-ui")>();
  return {
    ...actual,
    confirmDialog: vi.fn(async () => true),
  };
});

const NOW_SEC = Math.floor(Date.now() / 1000);
const ONE_HOUR_AGO = NOW_SEC - 3600;
const PAST_AIR_SEC = NOW_SEC - 86400 * 30;
const FUTURE_AIR_SEC = NOW_SEC + 86400 * 60;

const readyMovie: LibraryMonitor = {
  catalog_key: 1000000000000101,
  media_type: "movie",
  tmdb_id: 101,
  tvdb_id: 0,
  monitor_mode: "all",
  monitor_specials: false,
  quality_profile: "4K",
  status: "ready",
  tags: ["favorites", "sci-fi"],
  episodes_monitored: 0,
  episodes_total: 0,
  releases_ready: 1,
  releases_decayed: 0,
  releases_failed: 0,
  queue_pending: 0,
  added_at: ONE_HOUR_AGO,
  updated_at: ONE_HOUR_AGO,
};

const validatingMovie: LibraryMonitor = {
  ...readyMovie,
  catalog_key: 1000000000000102,
  tmdb_id: 102,
  quality_profile: "1080p",
  status: "queued",
  tags: ["action"],
  releases_ready: 0,
  queue_pending: 1,
};

const decayedMovie: LibraryMonitor = {
  ...readyMovie,
  catalog_key: 1000000000000103,
  tmdb_id: 103,
  quality_profile: "4K",
  status: "decayed",
  tags: ["favorites"],
  releases_ready: 0,
  releases_decayed: 1,
};

const unreleasedMovie: LibraryMonitor = {
  ...readyMovie,
  catalog_key: 1000000000000104,
  tmdb_id: 104,
  quality_profile: "4K",
  status: "missing",
  tags: [],
  releases_ready: 0,
};

const unmonitoredMovie: LibraryMonitor = {
  ...readyMovie,
  catalog_key: 1000000000000105,
  tmdb_id: 105,
  monitor_mode: "none",
  quality_profile: "1080p",
  status: "unmonitored",
  tags: [],
  releases_ready: 0,
};

const movieTitles: ReadonlyMap<string, TitleDetail> = new Map([
  [
    String(readyMovie.catalog_key),
    {
      key: String(readyMovie.catalog_key),
      type: "movie",
      title: "Dune: Part Two",
      year: 2024,
      releaseDate: "2024-03-01",
      collection: { id: 10, name: "Dune Collection" },
    },
  ],
  [
    String(validatingMovie.catalog_key),
    {
      key: String(validatingMovie.catalog_key),
      type: "movie",
      title: "Heatwave",
      year: 2025,
      releaseDate: "2025-05-01",
    },
  ],
  [
    String(decayedMovie.catalog_key),
    {
      key: String(decayedMovie.catalog_key),
      type: "movie",
      title: "Solaris Echo",
      year: 2023,
      releaseDate: "2023-09-12",
    },
  ],
  [
    String(unreleasedMovie.catalog_key),
    {
      key: String(unreleasedMovie.catalog_key),
      type: "movie",
      title: "Future Horizon",
      year: 2029,
      releaseDate: "2029-12-20",
      status: "In Production",
    },
  ],
  [
    String(unmonitoredMovie.catalog_key),
    {
      key: String(unmonitoredMovie.catalog_key),
      type: "movie",
      title: "Quiet Harbor",
      year: 2022,
      releaseDate: "2022-04-10",
    },
  ],
]);

const readyMovieRelease: LibraryValidatedRelease = {
  id: 501,
  catalog_key: readyMovie.catalog_key,
  season: 0,
  episode: 0,
  release_id: "rel-dune-2160p",
  release_title: "Dune.Part.Two.2024.2160p.REMUX.HEVC-GRP",
  indexer: "NZBgeek",
  quality_profile: "4K",
  size_bytes: 16 * 1024 * 1024 * 1024,
  nzb_blob_key: "nzb/rel-dune-2160p",
  status: "ready",
  par2_repairable: false,
  checked_at: ONE_HOUR_AGO,
  next_check_at: NOW_SEC + 86400,
  check_stage: 1,
};

const movieDetails: ReadonlyMap<string, LibraryMonitorDetailResponse> = new Map([
  [
    String(readyMovie.catalog_key),
    {
      monitor: readyMovie,
      episodes: [],
      releases: [readyMovieRelease],
      queue: [],
    },
  ],
  [
    String(decayedMovie.catalog_key),
    {
      monitor: decayedMovie,
      episodes: [],
      releases: [
        {
          ...readyMovieRelease,
          id: 502,
          catalog_key: decayedMovie.catalog_key,
          release_id: "rel-solaris-bad",
          release_title: "Solaris.Echo.2023.2160p.WEB-DL-GRP",
          status: "decayed",
          size_bytes: 8 * 1024 * 1024 * 1024,
        },
      ],
      queue: [],
    },
  ],
]);

const sampleShow: LibraryMonitor = {
  catalog_key: 2000000000000201,
  media_type: "show",
  tmdb_id: 201,
  tvdb_id: 99201,
  monitor_mode: "latest_season",
  monitor_specials: false,
  quality_profile: "4K",
  status: "partial",
  tags: ["sci-fi"],
  episodes_monitored: 2,
  episodes_total: 3,
  releases_ready: 1,
  releases_decayed: 0,
  releases_failed: 0,
  queue_pending: 0,
  added_at: ONE_HOUR_AGO,
  updated_at: ONE_HOUR_AGO,
};

const sampleShowTitle: TitleDetail = {
  key: String(sampleShow.catalog_key),
  type: "show",
  title: "Severance",
  year: 2022,
};

function makeShowEpisodes(): LibraryEpisodeMonitor[] {
  return [
    {
      catalog_key: sampleShow.catalog_key,
      season: 2,
      episode: 1,
      monitored: true,
      air_date: PAST_AIR_SEC,
    },
    {
      catalog_key: sampleShow.catalog_key,
      season: 2,
      episode: 2,
      monitored: true,
      air_date: FUTURE_AIR_SEC,
    },
    {
      catalog_key: sampleShow.catalog_key,
      season: 1,
      episode: 1,
      monitored: false,
      air_date: PAST_AIR_SEC,
    },
  ];
}

const sampleShowRelease: LibraryValidatedRelease = {
  id: 601,
  catalog_key: sampleShow.catalog_key,
  season: 2,
  episode: 1,
  release_id: "rel-sev-s02e01",
  release_title: "Severance.S02E01.2160p.WEB-DL.H265-GRP",
  indexer: "DrunkenSlug",
  quality_profile: "4K",
  size_bytes: 4 * 1024 * 1024 * 1024,
  nzb_blob_key: "nzb/rel-sev-s02e01",
  status: "ready",
  par2_repairable: true,
  checked_at: ONE_HOUR_AGO,
  next_check_at: NOW_SEC + 86400,
  check_stage: 0,
};

afterEach(() => {
  vi.unstubAllGlobals();
  vi.mocked(confirmDialog).mockClear();
  vi.mocked(confirmDialog).mockResolvedValue(true);
});

function stubFetch(handler: (url: string, init?: RequestInit) => Response | Promise<Response>) {
  const fn = vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
    const url = typeof input === "string" ? input : input instanceof URL ? input.href : input.url;
    return Promise.resolve(handler(url, init));
  });
  vi.stubGlobal("fetch", fn);
  return fn;
}

describe("LibraryMonitorList", () => {
  it("renders status badges and release metadata and filters by status, quality profile, and tag/collection", async () => {
    const allMovies = [
      readyMovie,
      validatingMovie,
      decayedMovie,
      unreleasedMovie,
      unmonitoredMovie,
    ];
    const requestedUrls: string[] = [];

    stubFetch((url) => {
      const parsed = new URL(url, "http://localhost");
      if (parsed.pathname === "/ether/api/library/monitors") {
        requestedUrls.push(parsed.pathname + parsed.search);
        const st = parsed.searchParams.get("status") ?? "";
        const prof = parsed.searchParams.get("quality_profile") ?? "";
        const tag = parsed.searchParams.get("tag") ?? "";
        const items = allMovies.filter(
          (m) =>
            (!st || m.status === st) &&
            (!prof || m.quality_profile === prof) &&
            (!tag || m.tags.includes(tag)),
        );
        return new Response(JSON.stringify({ items, total: items.length }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      return new Response("{}", { status: 200, headers: { "Content-Type": "application/json" } });
    });

    render(
      <LibraryMonitorList
        mediaType="movie"
        qualityProfiles={["4K", "1080p"]}
        initialTitles={movieTitles}
        initialDetails={movieDetails}
      />,
    );

    // Initial load shows all 5 movies with badges and stored release quality/size metadata.
    expect(await screen.findByText("Dune: Part Two")).toBeInTheDocument();
    expect(screen.getByText("Heatwave")).toBeInTheDocument();
    expect(screen.getByText("Solaris Echo")).toBeInTheDocument();
    expect(screen.getByText("Future Horizon")).toBeInTheDocument();
    expect(screen.getByText("Quiet Harbor")).toBeInTheDocument();

    expect(screen.getByText("Ready")).toBeInTheDocument();
    expect(screen.getByText("Validating")).toBeInTheDocument();
    expect(screen.getByText("Decayed")).toBeInTheDocument();
    expect(screen.getByText("Unreleased")).toBeInTheDocument();
    expect(screen.getByText("Unmonitored")).toBeInTheDocument();

    // Stored release quality + size metadata for ready movie.
    expect(screen.getByText(/2160p · 16\.0 GiB/)).toBeInTheDocument();

    // Filter by status: Validating -> queries GET /api/library/monitors?media_type=movie&status=queued
    fireEvent.click(screen.getByRole("button", { name: "Filter by status" }));
    fireEvent.click(await screen.findByRole("menuitemradio", { name: "Validating" }));
    await waitFor(() => {
      expect(requestedUrls.at(-1)).toContain("status=queued");
    });
    expect(screen.getByText("Heatwave")).toBeInTheDocument();
    expect(screen.queryByText("Dune: Part Two")).not.toBeInTheDocument();

    // Filter by status: Unreleased -> filters client-side without sending unsupported status=unreleased
    fireEvent.click(screen.getByRole("button", { name: "Filter by status" }));
    fireEvent.click(await screen.findByRole("menuitemradio", { name: "Unreleased" }));
    await waitFor(() => {
      expect(screen.getByText("Future Horizon")).toBeInTheDocument();
      expect(screen.queryByText("Heatwave")).not.toBeInTheDocument();
    });
    expect(requestedUrls.at(-1)).not.toContain("status=unreleased");

    // Reset filters, then filter by quality profile 4K and tag favorites.
    fireEvent.click(screen.getByRole("button", { name: "Clear filters" }));
    await screen.findByText("Dune: Part Two");

    fireEvent.click(screen.getByRole("button", { name: "Filter by quality profile" }));
    fireEvent.click(await screen.findByRole("menuitemradio", { name: "4K" }));
    await waitFor(() => {
      expect(requestedUrls.at(-1)).toContain("quality_profile=4K");
    });

    fireEvent.click(screen.getByRole("button", { name: "Filter by collection or tag" }));
    fireEvent.click(await screen.findByRole("menuitemradio", { name: "favorites" }));
    await waitFor(() => {
      expect(requestedUrls.at(-1)).toContain("tag=favorites");
    });
    expect(screen.getByText("Dune: Part Two")).toBeInTheDocument();
    expect(screen.getByText("Solaris Echo")).toBeInTheDocument();
    expect(screen.queryByText("Heatwave")).not.toBeInTheDocument();

    // Filter by collection "Dune Collection" narrows to Dune: Part Two only.
    fireEvent.click(screen.getByRole("button", { name: "Filter by collection or tag" }));
    fireEvent.click(await screen.findByRole("menuitemradio", { name: "Dune Collection" }));
    await waitFor(() => {
      expect(screen.getByText("Dune: Part Two")).toBeInTheDocument();
      expect(screen.queryByText("Solaris Echo")).not.toBeInTheDocument();
    });
  });

  it("toggles per-season and per-episode monitoring via PATCH /api/library/monitors/{key}/episodes", async () => {
    let episodes = makeShowEpisodes();
    const patchCalls: { url: string; headers: Headers; body: unknown }[] = [];

    stubFetch((url, init) => {
      const parsed = new URL(url, "http://localhost");
      const basePath = `/ether/api/library/monitors/${sampleShow.catalog_key}`;

      if (parsed.pathname === basePath && (!init?.method || init.method === "GET")) {
        return new Response(
          JSON.stringify({
            monitor: {
              ...sampleShow,
              episodes_monitored: episodes.filter((e) => e.monitored).length,
              episodes_total: episodes.length,
            },
            episodes,
            releases: [sampleShowRelease],
            queue: [],
          }),
          { status: 200, headers: { "Content-Type": "application/json" } },
        );
      }
      if (parsed.pathname === `${basePath}/episodes` && init?.method === "PATCH") {
        const body = JSON.parse(String(init.body)) as {
          season?: number;
          episode?: number;
          monitored?: boolean;
          episodes?: { season: number; episode: number; monitored: boolean }[];
        };
        patchCalls.push({ url: parsed.pathname, headers: new Headers(init.headers), body });
        if (body.season !== undefined && body.monitored !== undefined) {
          if (body.episode !== undefined) {
            episodes = episodes.map((ep) =>
              ep.season === body.season && ep.episode === body.episode
                ? { ...ep, monitored: body.monitored! }
                : ep,
            );
          } else {
            episodes = episodes.map((ep) =>
              ep.season === body.season ? { ...ep, monitored: body.monitored! } : ep,
            );
          }
        }
        if (body.episodes) {
          for (const upd of body.episodes) {
            episodes = episodes.map((ep) =>
              ep.season === upd.season && ep.episode === upd.episode
                ? { ...ep, monitored: upd.monitored }
                : ep,
            );
          }
        }
        return new Response(JSON.stringify({ episodes, updated: 1 }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      if (parsed.pathname.includes("/season/")) {
        return new Response(
          JSON.stringify({
            season: 2,
            episodes: [
              { key: "ep1", season: 2, episode: 1, title: "Hello, Ms. Cobel", aired: true },
              { key: "ep2", season: 2, episode: 2, title: "Goodbye, Mrs. Selvig", aired: false },
            ],
          }),
          { status: 200, headers: { "Content-Type": "application/json" } },
        );
      }
      return new Response("{}", { status: 200, headers: { "Content-Type": "application/json" } });
    });

    const onChanged = vi.fn();
    render(
      <MonitorDetailDrawer
        catalogKey={sampleShow.catalog_key}
        initialTitle={sampleShowTitle}
        qualityProfiles={["4K", "1080p"]}
        onClose={() => {}}
        onChanged={onChanged}
      />,
    );

    const dialog = await screen.findByRole("dialog", { name: "Severance" });

    // Season 2 is expanded by default with S02E01 Ready (with PAR2 repairable + 4.0 GiB) and S02E02 Unreleased.
    expect(await within(dialog).findByText("S02E01")).toBeInTheDocument();
    expect(within(dialog).getByText("S02E02")).toBeInTheDocument();
    expect(within(dialog).getByText("PAR2 repairable")).toBeInTheDocument();
    expect(within(dialog).getByText(/2160p · 4\.0 GiB/)).toBeInTheDocument();

    // Toggle per-episode monitor switch on S02E01 -> unmonitor S02E01.
    const ep1Switch = within(dialog).getByRole("switch", { name: "Monitor S02E01" });
    expect(ep1Switch).toBeChecked();
    fireEvent.click(ep1Switch);

    await waitFor(() => expect(patchCalls).toHaveLength(1));
    expect(patchCalls[0]!.headers.get("X-Ether-Request")).toBe("1");
    expect(patchCalls[0]!.body).toEqual({ season: 2, episode: 1, monitored: false });
    await waitFor(() => expect(ep1Switch).not.toBeChecked());

    // Toggle per-season monitor switch on Season 2 -> monitor entire Season 2.
    const season2Switch = within(dialog).getByRole("switch", { name: "Monitor Season 2" });
    expect(season2Switch).not.toBeChecked();
    fireEvent.click(season2Switch);

    await waitFor(() => expect(patchCalls).toHaveLength(2));
    expect(patchCalls[1]!.body).toEqual({ season: 2, monitored: true });
    await waitFor(() => expect(season2Switch).toBeChecked());

    // Select both episodes in Season 2 and click "Unmonitor selected" via BulkBar.
    fireEvent.click(within(dialog).getByRole("checkbox", { name: "Select S02E01" }));
    fireEvent.click(within(dialog).getByRole("checkbox", { name: "Select S02E02" }));
    fireEvent.click(within(dialog).getByRole("button", { name: "Unmonitor selected" }));

    await waitFor(() => expect(patchCalls).toHaveLength(3));
    expect(patchCalls[2]!.body).toEqual({
      episodes: [
        { season: 2, episode: 1, monitored: false },
        { season: 2, episode: 2, monitored: false },
      ],
    });
    expect(onChanged).toHaveBeenCalled();
  });

  it("triggers Auto-search, Re-verify now, Blocklist & replace, Remove from Library, and WI-5038 Interactive search hook", async () => {
    const actions: { method: string; path: string; body: unknown }[] = [];
    const interactiveTargets: InteractiveSearchTarget[] = [];
    const onRemoved = vi.fn();

    stubFetch((url, init) => {
      const parsed = new URL(url, "http://localhost");
      const method = (init?.method ?? "GET").toUpperCase();
      const body = init?.body ? JSON.parse(String(init.body)) : undefined;
      const basePath = `/ether/api/library/monitors/${readyMovie.catalog_key}`;

      if (parsed.pathname === basePath && method === "GET") {
        return new Response(
          JSON.stringify({
            monitor: readyMovie,
            episodes: [],
            releases: [readyMovieRelease],
            queue: [],
          }),
          { status: 200, headers: { "Content-Type": "application/json" } },
        );
      }
      if (parsed.pathname.startsWith(basePath)) {
        actions.push({ method, path: parsed.pathname, body });
      }
      if (parsed.pathname === `${basePath}/search` && method === "POST") {
        return new Response(JSON.stringify({ queued: [], created: 1 }), {
          status: 202,
          headers: { "Content-Type": "application/json" },
        });
      }
      if (parsed.pathname === `${basePath}/reverify` && method === "POST") {
        return new Response(
          JSON.stringify({
            playable: true,
            release: readyMovieRelease,
            verdict: {
              status: "complete",
              playable: true,
              total_articles: 100,
              checked_articles: 100,
              missing_articles: 0,
              missing_blocks: 0,
              recovery_blocks: 10,
              checked_ms: 25,
            },
          }),
          { status: 200, headers: { "Content-Type": "application/json" } },
        );
      }
      if (parsed.pathname === `${basePath}/blocklist` && method === "POST") {
        return new Response(
          JSON.stringify({
            blocklisted_release_id: readyMovieRelease.release_id,
            reason: "manual blocklist",
            release: { ...readyMovieRelease, status: "decayed" },
            queued: {
              id: 9,
              catalog_key: readyMovie.catalog_key,
              season: 0,
              episode: 0,
              reason: "decay_replace",
              state: "queued",
              attempts: 0,
              not_before: 0,
              created_at: NOW_SEC,
              updated_at: NOW_SEC,
            },
            created: true,
          }),
          { status: 200, headers: { "Content-Type": "application/json" } },
        );
      }
      if (parsed.pathname === basePath && method === "DELETE") {
        return new Response(null, { status: 204 });
      }
      return new Response("{}", { status: 200, headers: { "Content-Type": "application/json" } });
    });

    render(
      <MonitorDetailDrawer
        catalogKey={readyMovie.catalog_key}
        initialTitle={movieTitles.get(String(readyMovie.catalog_key)) ?? null}
        qualityProfiles={["4K"]}
        onClose={() => {}}
        onRemoved={onRemoved}
        onInteractiveSearch={(target) => interactiveTargets.push(target)}
        renderInteractiveSearch={(target, close) =>
          target ? (
            <div role="region" aria-label="Interactive search slot">
              <span>{`WI-5038:${target.catalogKey}`}</span>
              <button type="button" onClick={close}>
                Close slot
              </button>
            </div>
          ) : null
        }
      />,
    );

    const dialog = await screen.findByRole("dialog", { name: "Dune: Part Two" });
    expect(within(dialog).getByText(readyMovieRelease.release_title)).toBeInTheDocument();

    const openMenu = () => {
      fireEvent.click(within(dialog).getByRole("button", { name: "Actions" }));
    };

    // 1. Auto-search
    openMenu();
    fireEvent.click(await screen.findByRole("menuitem", { name: "Auto-search" }));
    await waitFor(() =>
      expect(actions.some((a) => a.method === "POST" && a.path.endsWith("/search"))).toBe(true),
    );

    // 2. Interactive search (WI-5038 slot)
    openMenu();
    fireEvent.click(await screen.findByRole("menuitem", { name: "Interactive search" }));
    expect(interactiveTargets).toHaveLength(1);
    expect(interactiveTargets[0]).toMatchObject({
      catalogKey: readyMovie.catalog_key,
      mediaType: "movie",
      title: "Dune: Part Two",
      qualityProfile: "4K",
    });
    expect(
      await screen.findByRole("region", { name: "Interactive search slot" }),
    ).toHaveTextContent(`WI-5038:${readyMovie.catalog_key}`);

    // 3. Re-verify now
    openMenu();
    fireEvent.click(await screen.findByRole("menuitem", { name: "Re-verify now" }));
    await waitFor(() =>
      expect(actions.some((a) => a.method === "POST" && a.path.endsWith("/reverify"))).toBe(true),
    );

    // 4. Blocklist & replace (prompts via confirmDialog)
    openMenu();
    fireEvent.click(await screen.findByRole("menuitem", { name: "Blocklist & replace" }));
    await waitFor(() =>
      expect(actions.some((a) => a.method === "POST" && a.path.endsWith("/blocklist"))).toBe(true),
    );
    expect(confirmDialog).toHaveBeenCalledWith(
      expect.objectContaining({ confirmLabel: "Blocklist & replace", tone: "danger" }),
    );

    // 5. Remove from Library (prompts via confirmDialog)
    openMenu();
    fireEvent.click(await screen.findByRole("menuitem", { name: "Remove from Library" }));
    await waitFor(() =>
      expect(
        actions.some(
          (a) =>
            a.method === "DELETE" &&
            a.path === `/ether/api/library/monitors/${readyMovie.catalog_key}`,
        ),
      ).toBe(true),
    );
    expect(confirmDialog).toHaveBeenCalledWith(
      expect.objectContaining({ confirmLabel: "Remove from Library", tone: "danger" }),
    );
    expect(onRemoved).toHaveBeenCalledWith(readyMovie.catalog_key);
  });

  it("mounts Movies and Shows status views at /libraries/movies and /libraries/shows", async () => {
    const { fake } = renderAppWith("/libraries/shows", (method, path) => {
      if (method === "GET" && path === "/library/monitors") {
        return { items: [sampleShow], total: 1 };
      }
      if (method === "GET" && path === `/library/monitors/${sampleShow.catalog_key}`) {
        return {
          monitor: sampleShow,
          episodes: makeShowEpisodes(),
          releases: [sampleShowRelease],
          queue: [],
        };
      }
      if (method === "POST" && path === `/catalog/title/${sampleShow.catalog_key}`) {
        return sampleShowTitle;
      }
      return undefined;
    });

    expect(await screen.findByText("Severance", {}, { timeout: 10000 })).toBeInTheDocument();
    expect(
      calls(fake, "GET", "/library/monitors").some((c) => c.path.includes("media_type=show")),
    ).toBe(true);
    expect(screen.getByRole("tab", { name: "All" })).toBeInTheDocument();
    expect(screen.getByRole("tab", { name: "Movies" })).toBeInTheDocument();
    expect(screen.getByRole("tab", { name: "Shows", selected: true })).toBeInTheDocument();
  });

  it("opens the detail drawer from ?key=&season= even when the title is not in the loaded list, and does not reopen after close", async () => {
    const { fake } = renderAppWith(
      `/libraries/shows?key=${sampleShow.catalog_key}&season=1&episode=1`,
      (method, path) => {
        if (method === "GET" && path === "/library/monitors") {
          return { items: [], total: 0 };
        }
        if (method === "GET" && path === `/library/monitors/${sampleShow.catalog_key}`) {
          return {
            monitor: sampleShow,
            episodes: makeShowEpisodes(),
            releases: [sampleShowRelease],
            queue: [],
          };
        }
        if (method === "POST" && path === `/catalog/title/${sampleShow.catalog_key}`) {
          return sampleShowTitle;
        }
        return undefined;
      },
    );

    const dialog = await screen.findByRole("dialog", { name: "Severance" }, { timeout: 10000 });
    expect(
      calls(fake, "GET", `/library/monitors/${sampleShow.catalog_key}`).length,
    ).toBeGreaterThan(0);

    // Season 1 is expanded alongside the latest season because of ?season=1.
    const season1 = await within(dialog).findByRole("button", { name: /^Season 1/ });
    await waitFor(() => expect(season1).toHaveAttribute("aria-expanded", "true"));
    expect(within(dialog).getByRole("button", { name: /^Season 2/ })).toHaveAttribute(
      "aria-expanded",
      "true",
    );

    // Closing drops the URL state, so the drawer stays closed.
    fireEvent.click(within(dialog).getByRole("button", { name: "Close" }));
    await waitFor(() => expect(screen.queryByRole("dialog", { name: "Severance" })).toBeNull());
    await new Promise((resolve) => setTimeout(resolve, 50));
    expect(screen.queryByRole("dialog", { name: "Severance" })).toBeNull();
  });

  it("parses ?key=, ?season= and ?episode= into a deep link and ignores invalid keys", () => {
    expect(parseLibraryDeepLink(new URLSearchParams("key=42&season=2&episode=5"))).toEqual({
      key: 42,
      season: 2,
      episode: 5,
    });
    expect(parseLibraryDeepLink(new URLSearchParams("key=42"))).toEqual({
      key: 42,
      season: null,
      episode: null,
    });
    expect(parseLibraryDeepLink(new URLSearchParams("key=abc"))).toBeNull();
    expect(parseLibraryDeepLink(new URLSearchParams("key=0"))).toBeNull();
    expect(parseLibraryDeepLink(new URLSearchParams(""))).toBeNull();
  });

  it("mounts unified All view at /libraries/all and searches across movies and shows", async () => {
    const duneTitle = movieTitles.get(String(readyMovie.catalog_key))!;
    const { fake } = renderAppWith("/libraries/all", (method, path) => {
      if (method === "GET" && path === "/library/monitors") {
        return { items: [readyMovie, sampleShow], total: 2 };
      }
      if (method === "GET" && path === `/library/monitors/${readyMovie.catalog_key}`) {
        return {
          monitor: readyMovie,
          episodes: [],
          releases: [],
          queue: [],
        };
      }
      if (method === "GET" && path === `/library/monitors/${sampleShow.catalog_key}`) {
        return {
          monitor: sampleShow,
          episodes: makeShowEpisodes(),
          releases: [sampleShowRelease],
          queue: [],
        };
      }
      if (method === "POST" && path === `/catalog/title/${readyMovie.catalog_key}`) {
        return duneTitle;
      }
      if (method === "POST" && path === `/catalog/title/${sampleShow.catalog_key}`) {
        return sampleShowTitle;
      }
      return undefined;
    });

    expect(await screen.findByText("Dune: Part Two", {}, { timeout: 10000 })).toBeInTheDocument();
    expect(await screen.findByText("Severance", {}, { timeout: 10000 })).toBeInTheDocument();
    expect(
      calls(fake, "GET", "/library/monitors").some((c) => !c.path.includes("media_type=")),
    ).toBe(true);

    const tablist = screen.getByRole("tablist", { name: "Libraries sections" });
    expect(within(tablist).getByRole("tab", { name: "Overview" })).toBeInTheDocument();
    expect(within(tablist).getByRole("tab", { name: "All", selected: true })).toBeInTheDocument();
    expect(within(tablist).getByRole("tab", { name: "Movies" })).toBeInTheDocument();
    expect(within(tablist).getByRole("tab", { name: "Shows" })).toBeInTheDocument();

    const searchInput = screen.getByLabelText("Filter monitored titles");
    fireEvent.change(searchInput, { target: { value: "Severance" } });
    expect(screen.queryByText("Dune: Part Two")).not.toBeInTheDocument();
    expect(screen.getByText("Severance")).toBeInTheDocument();

    fireEvent.change(searchInput, { target: { value: "Dune" } });
    expect(screen.getByText("Dune: Part Two")).toBeInTheDocument();
    expect(screen.queryByText("Severance")).not.toBeInTheDocument();
  });
});
