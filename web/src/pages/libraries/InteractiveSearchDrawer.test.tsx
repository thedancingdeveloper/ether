import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { MemoryRouter } from "react-router-dom";
import type { TitleDetail } from "../../lib/contract";
import { InteractiveSearchDrawer } from "./InteractiveSearchDrawer";
import type {
  LibraryCandidate,
  LibraryEpisodeMonitor,
  LibraryMonitor,
  LibraryValidatedRelease,
} from "./libraryMonitorsApi";
import { MonitorDetailDrawer } from "./MonitorDetailDrawer";
import { TitleInspector } from "./browser/TitleInspector";

const NOW_SEC = Math.floor(Date.now() / 1000);
const PAST_AIR_SEC = NOW_SEC - 86400 * 30;

const movieMonitor: LibraryMonitor = {
  catalog_key: 1000000000000301,
  media_type: "movie",
  tmdb_id: 301,
  tvdb_id: 0,
  monitor_mode: "all",
  monitor_specials: false,
  quality_profile: "4K",
  status: "missing",
  tags: [],
  episodes_monitored: 0,
  episodes_total: 0,
  releases_ready: 0,
  releases_decayed: 0,
  releases_failed: 0,
  queue_pending: 0,
  added_at: NOW_SEC - 3600,
  updated_at: NOW_SEC - 3600,
};

const movieTitle: TitleDetail = {
  key: String(movieMonitor.catalog_key),
  type: "movie",
  title: "Arrival",
  year: 2016,
  releaseDate: "2016-11-11",
};

const showMonitor: LibraryMonitor = {
  catalog_key: 2000000000000401,
  media_type: "show",
  tmdb_id: 401,
  tvdb_id: 99401,
  monitor_mode: "latest_season",
  monitor_specials: false,
  quality_profile: "4K",
  status: "missing",
  tags: [],
  episodes_monitored: 2,
  episodes_total: 2,
  releases_ready: 0,
  releases_decayed: 0,
  releases_failed: 0,
  queue_pending: 0,
  added_at: NOW_SEC - 3600,
  updated_at: NOW_SEC - 3600,
};

const showTitle: TitleDetail = {
  key: String(showMonitor.catalog_key),
  type: "show",
  title: "Andor",
  year: 2022,
};

const showEpisodes: LibraryEpisodeMonitor[] = [
  {
    catalog_key: showMonitor.catalog_key,
    season: 2,
    episode: 1,
    monitored: true,
    air_date: PAST_AIR_SEC,
  },
  {
    catalog_key: showMonitor.catalog_key,
    season: 2,
    episode: 2,
    monitored: true,
    air_date: PAST_AIR_SEC,
  },
];

const candidateHealthy: LibraryCandidate = {
  release_id: "rel-arrival-remux",
  title: "Arrival.2016.2160p.UHD.BluRay.REMUX.DV.HDR10.HEVC.TrueHD.Atmos-EPSiLON",
  indexer: "NZBgeek",
  size_bytes: 48 * 1024 * 1024 * 1024,
  age_hours: 120,
  pub_date: new Date((NOW_SEC - 120 * 3600) * 1000).toISOString(),
  score: 985,
  grabs: 64,
  bad: false,
  info: {
    height: 2160,
    source: "remux",
    videoCodec: "hevc",
    hdr10: true,
    dolbyVision: true,
    audioCodec: "truehd",
    channels: "7.1",
    atmos: true,
  },
};

const candidateRecent: LibraryCandidate = {
  release_id: "rel-arrival-webdl",
  title: "Arrival.2016.1080p.WEB-DL.DDP5.1.H264-FLUX",
  indexer: "DrunkenSlug",
  size_bytes: 8 * 1024 * 1024 * 1024,
  age_hours: 6,
  pub_date: new Date((NOW_SEC - 6 * 3600) * 1000).toISOString(),
  score: 710,
  grabs: 19,
  bad: false,
  info: {
    height: 1080,
    source: "webdl",
    videoCodec: "h264",
    audioCodec: "eac3",
    channels: "5.1",
  },
};

const candidateBlocklisted: LibraryCandidate = {
  release_id: "rel-arrival-bad",
  title: "Arrival.2016.2160p.WEB-DL.Broken-BADGRP",
  indexer: "NZBPlanet",
  size_bytes: 14 * 1024 * 1024 * 1024,
  age_hours: 48,
  pub_date: new Date((NOW_SEC - 48 * 3600) * 1000).toISOString(),
  score: 520,
  bad: true,
  password: true,
  info: {
    height: 2160,
    source: "webdl",
    videoCodec: "hevc",
  },
};

afterEach(() => {
  vi.unstubAllGlobals();
});

function stubFetch(handler: (url: string, init?: RequestInit) => Response | Promise<Response>) {
  const fn = vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
    const url = typeof input === "string" ? input : input instanceof URL ? input.href : input.url;
    return Promise.resolve(handler(url, init));
  });
  vi.stubGlobal("fetch", fn);
  return fn;
}

describe("InteractiveSearchDrawer", () => {
  it("renders ranked candidates with title, indexer, quality, size, age, score, and blocklisted indicator", async () => {
    const requestedUrls: string[] = [];

    stubFetch((url) => {
      const parsed = new URL(url, "http://localhost");
      requestedUrls.push(parsed.pathname + parsed.search);
      if (
        parsed.pathname === `/ether/api/library/monitors/${movieMonitor.catalog_key}/candidates`
      ) {
        return new Response(
          JSON.stringify({
            catalog_key: movieMonitor.catalog_key,
            season: 0,
            episode: 0,
            quality_profile: "4K",
            candidates: [candidateHealthy, candidateRecent, candidateBlocklisted],
            errors: ["NzbFinder: timeout"],
          }),
          { status: 200, headers: { "Content-Type": "application/json" } },
        );
      }
      return new Response("{}", { status: 200, headers: { "Content-Type": "application/json" } });
    });

    render(
      <InteractiveSearchDrawer
        target={{
          catalogKey: movieMonitor.catalog_key,
          mediaType: "movie",
          title: movieTitle.title,
          qualityProfile: "4K",
        }}
        qualityProfiles={["4K", "1080p"]}
        onClose={() => {}}
      />,
    );

    const dialog = await screen.findByRole("dialog", { name: "Interactive search" });

    // Verified request params (no season/episode for movies).
    await waitFor(() =>
      expect(
        requestedUrls.some(
          (u) =>
            u === `/ether/api/library/monitors/${movieMonitor.catalog_key}/candidates?profile=4K`,
        ),
      ).toBe(true),
    );

    // Partial indexer warning is displayed alongside candidates.
    expect(await within(dialog).findByText("Some indexers returned errors")).toBeInTheDocument();
    expect(within(dialog).getByText("NzbFinder: timeout")).toBeInTheDocument();

    // Candidate titles, indexers, qualities, sizes, ages, scores.
    expect(within(dialog).getByText(candidateHealthy.title)).toBeInTheDocument();
    expect(within(dialog).getByText("NZBgeek")).toBeInTheDocument();
    expect(within(dialog).getByText("4K Remux · HEVC · TRUEHD 7.1 Atmos")).toBeInTheDocument();
    expect(within(dialog).getByText("DV · HDR10")).toBeInTheDocument();
    expect(within(dialog).getByText("48.0 GiB")).toBeInTheDocument();
    expect(within(dialog).getByText("5 days")).toBeInTheDocument();
    expect(within(dialog).getByText("985")).toBeInTheDocument();

    expect(within(dialog).getByText(candidateRecent.title)).toBeInTheDocument();
    expect(within(dialog).getByText("DrunkenSlug")).toBeInTheDocument();
    expect(within(dialog).getByText("8.0 GiB")).toBeInTheDocument();
    expect(within(dialog).getByText("6 hrs")).toBeInTheDocument();
    expect(within(dialog).getByText("710")).toBeInTheDocument();

    // Blocklisted candidate renders Blocklisted & Password indicators and disables Grab & Validate.
    expect(within(dialog).getByText(candidateBlocklisted.title)).toBeInTheDocument();
    expect(within(dialog).getByText("Blocklisted")).toBeInTheDocument();
    expect(within(dialog).getByText("Password")).toBeInTheDocument();

    const blockedBtn = within(dialog).getByRole("button", {
      name: `Grab & Validate ${candidateBlocklisted.title}`,
    });
    expect(blockedBtn).toBeDisabled();

    const healthyBtn = within(dialog).getByRole("button", {
      name: `Grab & Validate ${candidateHealthy.title}`,
    });
    expect(healthyBtn).not.toBeDisabled();
  });

  it("submits Grab & Validate with progress feedback, displays Ready state, and handles 422 validation failures", async () => {
    const grabCalls: { body: unknown; headers: Headers }[] = [];
    let resolveFirstGrab!: (res: Response) => void;
    const onGrabbed = vi.fn();

    stubFetch((url, init) => {
      const parsed = new URL(url, "http://localhost");
      const basePath = `/ether/api/library/monitors/${movieMonitor.catalog_key}`;
      if (parsed.pathname === `${basePath}/candidates`) {
        return new Response(
          JSON.stringify({
            catalog_key: movieMonitor.catalog_key,
            season: 0,
            episode: 0,
            quality_profile: "4K",
            candidates: [candidateHealthy, candidateRecent],
          }),
          { status: 200, headers: { "Content-Type": "application/json" } },
        );
      }
      if (parsed.pathname === `${basePath}/grab` && init?.method === "POST") {
        const body = JSON.parse(String(init.body)) as { release_id: string };
        grabCalls.push({ body, headers: new Headers(init.headers) });
        if (body.release_id === candidateRecent.release_id) {
          return new Response(
            JSON.stringify({
              error: {
                code: "validation_failed",
                message: "too many missing articles for PAR2 repair",
              },
              verdict: {
                status: "unplayable",
                playable: false,
                total_articles: 200,
                checked_articles: 200,
                missing_articles: 32,
                missing_blocks: 32,
                recovery_blocks: 10,
                checked_ms: 145,
                reason: "too many missing articles for PAR2 repair",
              },
            }),
            { status: 422, headers: { "Content-Type": "application/json" } },
          );
        }
        return new Promise<Response>((resolve) => {
          resolveFirstGrab = resolve;
        });
      }
      return new Response("{}", { status: 200, headers: { "Content-Type": "application/json" } });
    });

    render(
      <InteractiveSearchDrawer
        target={{
          catalogKey: movieMonitor.catalog_key,
          mediaType: "movie",
          title: movieTitle.title,
          qualityProfile: "4K",
        }}
        qualityProfiles={["4K"]}
        onClose={() => {}}
        onGrabbed={onGrabbed}
      />,
    );

    const dialog = await screen.findByRole("dialog", { name: "Interactive search" });
    const recentBtn = await within(dialog).findByRole("button", {
      name: `Grab & Validate ${candidateRecent.title}`,
    });

    // 1. Trigger a grab that fails validation (422) -> shows verdict details and blocklists the candidate.
    fireEvent.click(recentBtn);

    expect(await within(dialog).findByText("Validation failed")).toBeInTheDocument();
    expect(
      within(dialog).getByText("too many missing articles for PAR2 repair"),
    ).toBeInTheDocument();
    expect(within(dialog).getByText(/32 missing of 200 articles/)).toBeInTheDocument();
    expect(within(dialog).getByText("Blocklisted")).toBeInTheDocument();
    expect(recentBtn).toBeDisabled();
    expect(onGrabbed).not.toHaveBeenCalled();

    // 2. Trigger a grab that succeeds -> shows in-flight validation progress, then Ready verdict & calls onGrabbed.
    const healthyBtn = within(dialog).getByRole("button", {
      name: `Grab & Validate ${candidateHealthy.title}`,
    });
    fireEvent.click(healthyBtn);

    expect(await within(dialog).findByText("Grabbing and validating release…")).toBeInTheDocument();
    expect(healthyBtn).toBeDisabled();
    expect(grabCalls).toHaveLength(2);
    expect(grabCalls[1]!.headers.get("X-Ether-Request")).toBe("1");
    expect(grabCalls[1]!.body).toEqual({
      release_id: candidateHealthy.release_id,
      quality_profile: "4K",
    });

    const validatedRelease: LibraryValidatedRelease = {
      id: 901,
      catalog_key: movieMonitor.catalog_key,
      season: 0,
      episode: 0,
      release_id: candidateHealthy.release_id,
      release_title: candidateHealthy.title,
      indexer: candidateHealthy.indexer,
      quality_profile: "4K",
      size_bytes: candidateHealthy.size_bytes,
      nzb_blob_key: "nzb/rel-arrival-remux",
      status: "ready",
      par2_repairable: true,
      checked_at: NOW_SEC,
      next_check_at: NOW_SEC + 86400,
      check_stage: 0,
    };

    resolveFirstGrab(
      new Response(
        JSON.stringify({
          release: validatedRelease,
          verdict: {
            status: "repairable",
            playable: true,
            total_articles: 450,
            checked_articles: 450,
            missing_articles: 0,
            missing_blocks: 0,
            recovery_blocks: 24,
            checked_ms: 92,
          },
        }),
        { status: 200, headers: { "Content-Type": "application/json" } },
      ),
    );

    expect(await within(dialog).findByText("Release validated and Ready")).toBeInTheDocument();
    expect(within(dialog).getByText("PAR2 repairable")).toBeInTheDocument();
    expect(within(dialog).getByText(/450 \/ 450 articles verified/)).toBeInTheDocument();
    expect(onGrabbed).toHaveBeenCalledTimes(1);
    expect(onGrabbed).toHaveBeenCalledWith(
      expect.objectContaining({
        release: expect.objectContaining({
          release_id: candidateHealthy.release_id,
          status: "ready",
        }),
      }),
    );
  });

  it("opens from Episode ActionMenu in MonitorDetailDrawer, grabs a candidate, and refreshes the episode Ready state", async () => {
    const episodeCandidate: LibraryCandidate = {
      release_id: "rel-andor-s02e01",
      title: "Andor.S02E01.2160p.DSNP.WEB-DL.DDP5.1.H265-NTb",
      indexer: "NZBgeek",
      size_bytes: 6 * 1024 * 1024 * 1024,
      age_hours: 18,
      score: 940,
      bad: false,
      info: { height: 2160, source: "webdl", videoCodec: "hevc", audioCodec: "eac3" },
    };

    let storedReleases: LibraryValidatedRelease[] = [];
    const candidateRequests: string[] = [];
    const grabBodies: unknown[] = [];
    const onChanged = vi.fn();

    stubFetch((url, init) => {
      const parsed = new URL(url, "http://localhost");
      const method = (init?.method ?? "GET").toUpperCase();
      const basePath = `/ether/api/library/monitors/${showMonitor.catalog_key}`;

      if (parsed.pathname === basePath && method === "GET") {
        return new Response(
          JSON.stringify({
            monitor: {
              ...showMonitor,
              releases_ready: storedReleases.length,
              status: storedReleases.length > 0 ? "partial" : "missing",
            },
            episodes: showEpisodes,
            releases: storedReleases,
            queue: [],
          }),
          { status: 200, headers: { "Content-Type": "application/json" } },
        );
      }
      if (parsed.pathname === `${basePath}/candidates` && method === "GET") {
        candidateRequests.push(parsed.pathname + parsed.search);
        return new Response(
          JSON.stringify({
            catalog_key: showMonitor.catalog_key,
            season: 2,
            episode: 1,
            quality_profile: "4K",
            candidates: [episodeCandidate],
          }),
          { status: 200, headers: { "Content-Type": "application/json" } },
        );
      }
      if (parsed.pathname === `${basePath}/grab` && method === "POST") {
        const body = JSON.parse(String(init?.body ?? "{}"));
        grabBodies.push(body);
        const rel: LibraryValidatedRelease = {
          id: 777,
          catalog_key: showMonitor.catalog_key,
          season: 2,
          episode: 1,
          release_id: episodeCandidate.release_id,
          release_title: episodeCandidate.title,
          indexer: episodeCandidate.indexer,
          quality_profile: "4K",
          size_bytes: episodeCandidate.size_bytes,
          nzb_blob_key: "nzb/rel-andor-s02e01",
          status: "ready",
          par2_repairable: false,
          checked_at: NOW_SEC,
          next_check_at: NOW_SEC + 86400,
          check_stage: 0,
        };
        storedReleases = [rel];
        return new Response(
          JSON.stringify({
            release: rel,
            verdict: {
              status: "complete",
              playable: true,
              total_articles: 150,
              checked_articles: 150,
              missing_articles: 0,
              missing_blocks: 0,
              recovery_blocks: 15,
              checked_ms: 61,
            },
          }),
          { status: 200, headers: { "Content-Type": "application/json" } },
        );
      }
      return new Response("{}", { status: 200, headers: { "Content-Type": "application/json" } });
    });

    render(
      <MonitorDetailDrawer
        catalogKey={showMonitor.catalog_key}
        initialTitle={showTitle}
        qualityProfiles={["4K", "1080p"]}
        onClose={() => {}}
        onChanged={onChanged}
      />,
    );

    const detailDialog = await screen.findByRole("dialog", { name: "Andor" });
    expect(await within(detailDialog).findByText("S02E01")).toBeInTheDocument();

    // Open S02E01 ActionMenu -> Interactive search.
    fireEvent.click(within(detailDialog).getByRole("button", { name: "More actions for S02E01" }));
    fireEvent.click(await screen.findByRole("menuitem", { name: "Interactive search" }));

    const searchDialog = await screen.findByRole("dialog", { name: "Interactive search" });
    expect(within(searchDialog).getByText("Andor · S02E01")).toBeInTheDocument();
    expect(await within(searchDialog).findByText(episodeCandidate.title)).toBeInTheDocument();

    expect(candidateRequests).toContain(
      `/ether/api/library/monitors/${showMonitor.catalog_key}/candidates?season=2&episode=1&profile=4K`,
    );

    // Grab & Validate -> sends season=2, episode=1 and refreshes parent MonitorDetailDrawer to Ready!
    fireEvent.click(
      within(searchDialog).getByRole("button", {
        name: `Grab & Validate ${episodeCandidate.title}`,
      }),
    );

    expect(
      await within(searchDialog).findByText("Release validated and Ready"),
    ).toBeInTheDocument();
    expect(grabBodies).toEqual([
      {
        release_id: episodeCandidate.release_id,
        season: 2,
        episode: 1,
        quality_profile: "4K",
      },
    ]);

    // Parent detail drawer refreshed and now displays the newly validated Ready release on S02E01.
    await waitFor(() => expect(onChanged).toHaveBeenCalled());
    await waitFor(() =>
      expect(within(detailDialog).getByText(episodeCandidate.title)).toBeInTheDocument(),
    );
    expect(within(detailDialog).getByText("Ready")).toBeInTheDocument();
  });

  it("opens Interactive Search drawer directly from TitleInspector ActionMenu", async () => {
    stubFetch((url, init) => {
      const parsed = new URL(url, "http://localhost");
      const method = (init?.method ?? "GET").toUpperCase();
      if (parsed.pathname === `/ether/api/catalog/title/${movieMonitor.catalog_key}`) {
        return new Response(JSON.stringify(movieTitle), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      if (
        parsed.pathname === `/ether/api/library/monitors/${movieMonitor.catalog_key}` &&
        method === "GET"
      ) {
        return new Response(
          JSON.stringify({
            monitor: movieMonitor,
            episodes: [],
            releases: [],
            queue: [],
          }),
          { status: 200, headers: { "Content-Type": "application/json" } },
        );
      }
      if (
        parsed.pathname === `/ether/api/library/monitors/${movieMonitor.catalog_key}/candidates` &&
        method === "GET"
      ) {
        return new Response(
          JSON.stringify({
            catalog_key: movieMonitor.catalog_key,
            season: 0,
            episode: 0,
            quality_profile: "4K",
            candidates: [candidateHealthy],
          }),
          { status: 200, headers: { "Content-Type": "application/json" } },
        );
      }
      if (parsed.pathname.includes("/warm")) {
        return new Response(JSON.stringify({ titles: [] }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      return new Response(JSON.stringify({}), {
        status: 200,
        headers: { "Content-Type": "application/json" },
      });
    });

    render(
      <MemoryRouter>
        <TitleInspector titleKey={String(movieMonitor.catalog_key)} onClose={() => {}} />
      </MemoryRouter>,
    );

    const inspector = await screen.findByRole("dialog", { name: "Arrival" });
    const menuBtn = await within(inspector).findByRole("button", {
      name: "Library actions for Arrival",
    });
    fireEvent.click(menuBtn);
    fireEvent.click(await screen.findByRole("menuitem", { name: "Interactive search" }));

    const searchDialog = await screen.findByRole("dialog", { name: "Interactive search" });
    expect(await within(searchDialog).findByText(candidateHealthy.title)).toBeInTheDocument();
  });
});
