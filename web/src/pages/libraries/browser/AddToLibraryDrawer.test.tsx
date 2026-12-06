import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { TitleCard } from "../../../lib/contract";
import { calls } from "../../../test/harness";
import { renderAppWith } from "../../../test/routes";
import type { LibraryMonitor } from "../libraryMonitorsApi";
import { AddToLibraryDrawer } from "./AddToLibraryDrawer";

const sampleShow: TitleCard = {
  key: "2000000000000100",
  title: "Harbor Lights",
  type: "show",
  year: 2024,
  rating: 8.4,
  summary: "A coastal mystery series.",
};

const sampleMovie: TitleCard = {
  key: "1000000000000200",
  title: "Glass Orchard",
  type: "movie",
  year: 2025,
  rating: 7.9,
  summary: "A quiet architectural thriller.",
};

const existingMovieMonitor: LibraryMonitor = {
  catalog_key: 1000000000000200,
  media_type: "movie",
  tmdb_id: 200,
  tvdb_id: 0,
  monitor_mode: "all",
  monitor_specials: false,
  quality_profile: "4K",
  status: "ready",
  tags: [],
  episodes_monitored: 0,
  episodes_total: 0,
  releases_ready: 1,
  releases_decayed: 0,
  releases_failed: 0,
  queue_pending: 0,
  added_at: 1700000000,
  updated_at: 1700000000,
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

describe("AddToLibraryDrawer", () => {
  it("preselects Latest season for shows, lists all Sonarr-style monitor options, and submits the expected default payload", async () => {
    const posted: { url: string; headers: Headers; body: unknown }[] = [];
    stubFetch((url, init) => {
      if (url.endsWith("/ether/api/library/monitors") && init?.method === "POST") {
        const body = JSON.parse(String(init.body));
        posted.push({ url, headers: new Headers(init.headers), body });
        return new Response(
          JSON.stringify({
            monitor: {
              ...existingMovieMonitor,
              catalog_key: body.catalog_key,
              media_type: body.media_type,
              tmdb_id: body.tmdb_id,
              monitor_mode: body.monitor_mode,
              monitor_specials: body.monitor_specials,
              quality_profile: body.quality_profile,
              status: "queued",
            },
            episodes: [],
            queued: [],
          }),
          { status: 201, headers: { "Content-Type": "application/json" } },
        );
      }
      return new Response(JSON.stringify({}), {
        status: 200,
        headers: { "Content-Type": "application/json" },
      });
    });

    const onAdded = vi.fn();
    const onClose = vi.fn();
    render(
      <AddToLibraryDrawer
        open
        initialTitle={sampleShow}
        qualityProfiles={["4K", "1080p"]}
        defaultQualityProfile="4K"
        onClose={onClose}
        onAdded={onAdded}
      />,
    );

    const dialog = await screen.findByRole("dialog", { name: "Add to Library" });
    expect(within(dialog).getByRole("heading", { name: "Harbor Lights" })).toBeInTheDocument();

    // Default show monitor scope is "Latest season".
    const scopeTrigger = within(dialog).getByLabelText("Monitor scope");
    expect(scopeTrigger).toHaveTextContent("Latest season");

    // Open the monitor scope dropdown and verify all 9 Sonarr-style modes exist in order.
    fireEvent.click(scopeTrigger);
    const listbox = await screen.findByRole("listbox");
    const optionLabels = within(listbox)
      .getAllByRole("option")
      .map((el) => el.textContent ?? "");
    const expectedModes = [
      "Latest season",
      "All episodes",
      "Future episodes",
      "Missing episodes",
      "Existing episodes",
      "Recent episodes",
      "First season",
      "Pilot episode",
      "None",
    ];
    expect(optionLabels).toHaveLength(expectedModes.length);
    for (let i = 0; i < expectedModes.length; i++) {
      expect(optionLabels[i]).toContain(expectedModes[i]);
    }
    // Close by re-selecting Latest season.
    fireEvent.click(within(listbox).getByRole("option", { name: /Latest season/ }));

    // Independent Monitor specials toggle defaults to false; Search & validate now defaults to true.
    expect(within(dialog).getByRole("switch", { name: "Monitor specials" })).not.toBeChecked();
    expect(within(dialog).getByRole("switch", { name: "Search & validate now" })).toBeChecked();
    expect(within(dialog).getByLabelText("Quality profile")).toHaveTextContent("4K");

    // Submit with default selections.
    fireEvent.click(within(dialog).getByRole("button", { name: "Add to Library" }));

    await waitFor(() => expect(posted).toHaveLength(1));
    expect(posted[0]!.headers.get("X-Ether-Request")).toBe("1");
    expect(posted[0]!.headers.get("Content-Type")).toBe("application/json");
    expect(posted[0]!.body).toEqual({
      catalog_key: 2000000000000100,
      media_type: "show",
      tmdb_id: 100,
      monitor_mode: "latest_season",
      monitor_specials: false,
      quality_profile: "4K",
      search_now: true,
    });
    expect(onAdded).toHaveBeenCalledTimes(1);
    expect(onClose).toHaveBeenCalledTimes(1);
  });

  it("submits custom show monitor scope, Monitor specials toggle, quality profile, and Search & validate now", async () => {
    const posted: unknown[] = [];
    stubFetch((url, init) => {
      if (url.endsWith("/ether/api/library/monitors") && init?.method === "POST") {
        const body = JSON.parse(String(init.body));
        posted.push(body);
        return new Response(
          JSON.stringify({
            monitor: { ...existingMovieMonitor, ...body, status: "missing" },
            episodes: [],
            queued: [],
          }),
          { status: 201, headers: { "Content-Type": "application/json" } },
        );
      }
      return new Response("{}", { status: 200, headers: { "Content-Type": "application/json" } });
    });

    render(
      <AddToLibraryDrawer
        open
        initialTitle={sampleShow}
        qualityProfiles={["4K", "1080p"]}
        defaultQualityProfile="4K"
        onClose={() => {}}
      />,
    );

    const dialog = await screen.findByRole("dialog", { name: "Add to Library" });

    // Switch monitor scope to Missing episodes.
    fireEvent.click(within(dialog).getByLabelText("Monitor scope"));
    fireEvent.click(await screen.findByRole("option", { name: /Missing episodes/ }));

    // Enable Monitor specials.
    fireEvent.click(within(dialog).getByRole("switch", { name: "Monitor specials" }));
    expect(within(dialog).getByRole("switch", { name: "Monitor specials" })).toBeChecked();

    // Switch quality profile to 1080p.
    fireEvent.click(within(dialog).getByLabelText("Quality profile"));
    fireEvent.click(await screen.findByRole("option", { name: "1080p" }));

    // Disable Search & validate now.
    fireEvent.click(within(dialog).getByRole("switch", { name: "Search & validate now" }));
    expect(within(dialog).getByRole("switch", { name: "Search & validate now" })).not.toBeChecked();

    fireEvent.click(within(dialog).getByRole("button", { name: "Add to Library" }));

    await waitFor(() => expect(posted).toHaveLength(1));
    expect(posted[0]).toEqual({
      catalog_key: 2000000000000100,
      media_type: "show",
      tmdb_id: 100,
      monitor_mode: "missing",
      monitor_specials: true,
      quality_profile: "1080p",
      search_now: false,
    });
  });

  it("handles movie monitor toggle and submit payload without show-only controls", async () => {
    const posted: unknown[] = [];
    stubFetch((url, init) => {
      if (url.endsWith("/ether/api/library/monitors") && init?.method === "POST") {
        const body = JSON.parse(String(init.body));
        posted.push(body);
        return new Response(
          JSON.stringify({
            monitor: { ...existingMovieMonitor, ...body, status: "unmonitored" },
            episodes: [],
            queued: [],
          }),
          { status: 201, headers: { "Content-Type": "application/json" } },
        );
      }
      return new Response("{}", { status: 200, headers: { "Content-Type": "application/json" } });
    });

    render(
      <AddToLibraryDrawer
        open
        initialTitle={sampleMovie}
        qualityProfiles={["4K"]}
        defaultQualityProfile="4K"
        onClose={() => {}}
      />,
    );

    const dialog = await screen.findByRole("dialog", { name: "Add to Library" });
    expect(within(dialog).queryByLabelText("Monitor scope")).toBeNull();
    expect(within(dialog).queryByRole("switch", { name: "Monitor specials" })).toBeNull();

    const monitorMovie = within(dialog).getByRole("switch", { name: "Monitor movie" });
    expect(monitorMovie).toBeChecked();
    fireEvent.click(monitorMovie);
    fireEvent.click(within(dialog).getByRole("switch", { name: "Search & validate now" }));
    fireEvent.click(within(dialog).getByRole("button", { name: "Add to Library" }));

    await waitFor(() => expect(posted).toHaveLength(1));
    expect(posted[0]).toEqual({
      catalog_key: 1000000000000200,
      media_type: "movie",
      tmdb_id: 200,
      monitor_mode: "none",
      monitor_specials: false,
      quality_profile: "4K",
      search_now: false,
    });
  });

  it("searches TMDB in Discover mode, shows In Library badge/link for monitored titles, and adds new shows", async () => {
    const posted: unknown[] = [];
    stubFetch((url, init) => {
      if (url.includes("/ether/api/catalog/search")) {
        return new Response(JSON.stringify({ items: [sampleMovie, sampleShow] }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      if (url.endsWith("/ether/api/library/monitors") && init?.method === "POST") {
        const body = JSON.parse(String(init.body));
        posted.push(body);
        return new Response(
          JSON.stringify({
            monitor: { ...existingMovieMonitor, ...body, status: "queued" },
            episodes: [],
            queued: [],
          }),
          { status: 201, headers: { "Content-Type": "application/json" } },
        );
      }
      return new Response("{}", { status: 200, headers: { "Content-Type": "application/json" } });
    });

    const onOpenDetail = vi.fn();
    render(
      <AddToLibraryDrawer
        open
        monitors={new Map([[sampleMovie.key, existingMovieMonitor]])}
        qualityProfiles={["4K", "1080p"]}
        defaultQualityProfile="4K"
        onClose={() => {}}
        onOpenDetail={onOpenDetail}
      />,
    );

    const dialog = await screen.findByRole("dialog", { name: "Add to Library" });
    fireEvent.change(within(dialog).getByRole("textbox", { name: "Search TMDB" }), {
      target: { value: "Harbor" },
    });

    const list = await within(dialog).findByRole("list", { name: "Discover results" });
    const rows = within(list).getAllByRole("listitem");
    expect(rows).toHaveLength(2);

    // Already-monitored movie shows "In Library" badge and "View details" action.
    expect(within(rows[0]!).getByText("In Library")).toBeInTheDocument();
    expect(within(rows[0]!).queryByRole("button", { name: "Add to Library" })).toBeNull();
    fireEvent.click(within(rows[0]!).getByRole("button", { name: "View details" }));
    expect(onOpenDetail).toHaveBeenCalledWith(sampleMovie.key, sampleMovie);

    // Unmonitored show offers "Add to Library" which opens options with Latest season default.
    fireEvent.click(within(rows[1]!).getByRole("button", { name: "Add to Library" }));
    const scope = await within(dialog).findByLabelText("Monitor scope");
    expect(scope).toHaveTextContent("Latest season");

    fireEvent.click(within(dialog).getByRole("button", { name: "Add to Library" }));
    await waitFor(() => expect(posted).toHaveLength(1));
    expect(posted[0]).toMatchObject({
      catalog_key: 2000000000000100,
      media_type: "show",
      monitor_mode: "latest_season",
      monitor_specials: false,
      quality_profile: "4K",
      search_now: true,
    });
  });

  it("shows In Library badge and View details link when opened directly on a monitored title", async () => {
    const onOpenDetail = vi.fn();
    const onClose = vi.fn();
    render(
      <AddToLibraryDrawer
        open
        initialTitle={sampleMovie}
        monitors={new Map([[sampleMovie.key, existingMovieMonitor]])}
        qualityProfiles={["4K", "1080p"]}
        defaultQualityProfile="4K"
        onClose={onClose}
        onOpenDetail={onOpenDetail}
      />,
    );

    const dialog = await screen.findByRole("dialog", { name: "Add to Library" });
    expect(within(dialog).getByText("In Library")).toBeInTheDocument();
    expect(within(dialog).getByText("This title is already in your Library.")).toBeInTheDocument();
    expect(within(dialog).queryByRole("button", { name: "Add to Library" })).toBeNull();

    fireEvent.click(within(dialog).getByRole("button", { name: "View details" }));
    expect(onClose).toHaveBeenCalledTimes(1);
    expect(onOpenDetail).toHaveBeenCalledWith(sampleMovie.key, sampleMovie);
  });

  it("displays an error panel without closing when POST /api/library/monitors fails", async () => {
    stubFetch((url, init) => {
      if (url.endsWith("/ether/api/library/monitors") && init?.method === "POST") {
        return new Response(
          JSON.stringify({ error: { code: "unavailable", message: "Store unavailable" } }),
          { status: 503, headers: { "Content-Type": "application/json" } },
        );
      }
      return new Response("{}", { status: 200, headers: { "Content-Type": "application/json" } });
    });

    const onClose = vi.fn();
    render(
      <AddToLibraryDrawer
        open
        initialTitle={sampleShow}
        qualityProfiles={["4K"]}
        defaultQualityProfile="4K"
        onClose={onClose}
      />,
    );

    const dialog = await screen.findByRole("dialog", { name: "Add to Library" });
    fireEvent.click(within(dialog).getByRole("button", { name: "Add to Library" }));
    expect(await within(dialog).findByText("Store unavailable")).toBeInTheDocument();
    expect(onClose).not.toHaveBeenCalled();
  });

  it("integrates Add to Library and In Library badge in CatalogBrowser and TitleInspector", async () => {
    const { fake } = renderAppWith("/libraries/2", (_method, path) => {
      if (path === "/catalog/browse") return { items: [sampleShow], total: 1 };
      if (path === `/catalog/title/${sampleShow.key}`) {
        return { ...sampleShow, status: "Returning Series", seasonCount: 2, episodeCount: 16 };
      }
      return undefined;
    });

    // Click the per-card Add to Library button in the TV shows browser.
    const addBtn = await screen.findByRole(
      "button",
      { name: "Add Harbor Lights to Library" },
      { timeout: 15000 },
    );
    fireEvent.click(addBtn);

    const addDialog = await screen.findByRole("dialog", { name: "Add to Library" });
    expect(within(addDialog).getByLabelText("Monitor scope")).toHaveTextContent("Latest season");
    fireEvent.click(within(addDialog).getByRole("button", { name: "Add to Library" }));

    await waitFor(() => expect(calls(fake, "POST", "/library/monitors")).toHaveLength(1));
    expect(calls(fake, "POST", "/library/monitors")[0]!.body).toMatchObject({
      catalog_key: 2000000000000100,
      media_type: "show",
      monitor_mode: "latest_season",
      monitor_specials: false,
      search_now: true,
    });

    // Card now displays the "In Library" badge which opens the title detail drawer.
    const inLibBadge = await screen.findByRole("button", { name: "Harbor Lights — In Library" });
    fireEvent.click(inLibBadge);

    const detail = await screen.findByRole("dialog", { name: "Harbor Lights" });
    expect(await within(detail).findByText("In Library")).toBeInTheDocument();
  });

  it("adds an unmonitored title directly from TitleInspector and flips to In Library", async () => {
    const { fake } = renderAppWith(`/libraries/1?title=${sampleMovie.key}`, (_method, path) => {
      if (path === "/catalog/browse") return { items: [sampleMovie], total: 1 };
      if (path === `/catalog/title/${sampleMovie.key}`) {
        return { ...sampleMovie, status: "Released" };
      }
      return undefined;
    });

    const detail = await screen.findByRole("dialog", { name: "Glass Orchard" }, { timeout: 15000 });
    fireEvent.click(within(detail).getByRole("button", { name: "Add to Library" }));

    const addDialog = await screen.findByRole("dialog", { name: "Add to Library" });
    fireEvent.click(within(addDialog).getByRole("button", { name: "Add to Library" }));

    await waitFor(() => expect(calls(fake, "POST", "/library/monitors")).toHaveLength(1));
    expect(calls(fake, "POST", "/library/monitors")[0]!.body).toMatchObject({
      catalog_key: 1000000000000200,
      media_type: "movie",
      monitor_mode: "all",
      monitor_specials: false,
      search_now: true,
    });
    expect(await within(detail).findByText("In Library")).toBeInTheDocument();
  });
});
