import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import {
  ArrLibraryImport,
  ArrLibraryImportCards,
  ArrLibraryImportDrawer,
} from "../components/ArrLibraryImport";

function jsonResponse(body: unknown, status = 200) {
  return new Response(JSON.stringify(body), {
    status,
    headers: { "Content-Type": "application/json" },
  });
}

describe("ArrLibraryImport", () => {
  it("previews and imports monitored Radarr movies and sends expected payload", async () => {
    const fetch = vi.fn(async (_url: unknown, init?: RequestInit) => {
      const req = JSON.parse(init?.body as string) as {
        type: string;
        url: string;
        api_key: string;
        quality_profile: string;
        queue_search: boolean;
        dry_run: boolean;
      };
      return jsonResponse({
        type: req.type,
        dry_run: req.dry_run,
        quality_profile: req.quality_profile,
        fetched: 3,
        imported: 1,
        created: req.dry_run ? 1 : 1,
        updated: 0,
        episodes_imported: 0,
        episodes_monitored: 0,
        queued: req.dry_run ? 0 : 1,
        skipped_unmonitored: 1,
        skipped_missing_id: 1,
        warnings: ['Skipped movie "Mystery": missing TMDB ID'],
        items: [
          {
            catalog_key: 1000000000000550,
            media_type: "movie",
            title: "Fight Club",
            year: 1999,
            tmdb_id: 550,
            created: true,
            queued: req.dry_run ? 0 : 1,
          },
        ],
      });
    });
    vi.stubGlobal("fetch", fetch);

    const onImported = vi.fn();
    render(<ArrLibraryImport onImported={onImported} />);

    expect(screen.getByRole("button", { name: "Preview" })).toBeDisabled();
    expect(screen.getByRole("button", { name: "Import" })).toBeDisabled();

    fireEvent.change(screen.getByLabelText("Server URL"), {
      target: { value: "http://radarr.test:7878" },
    });
    fireEvent.change(screen.getByLabelText("API key"), {
      target: { value: "radarr-key-123" },
    });
    fireEvent.change(screen.getByLabelText("Quality profile"), {
      target: { value: "4k-hdr" },
    });

    fireEvent.click(screen.getByRole("button", { name: "Preview" }));
    await screen.findByText("1 monitored title ready to import");
    expect(screen.getByText("Fight Club (1999)")).toBeInTheDocument();
    expect(screen.getByText("Skipped 1 unmonitored title")).toBeInTheDocument();
    expect(screen.getByText("Skipped 1 title without a TMDB ID")).toBeInTheDocument();
    expect(screen.getByText("Worth knowing")).toBeInTheDocument();
    expect(onImported).not.toHaveBeenCalled();

    fireEvent.click(screen.getByRole("button", { name: "Import" }));
    await screen.findByText("Imported 1 monitored title");
    expect(onImported).toHaveBeenCalledTimes(1);

    expect(fetch).toHaveBeenCalledTimes(2);
    const [firstCall, secondCall] = fetch.mock.calls as unknown as [string, RequestInit][];
    expect(firstCall).toBeDefined();
    expect(secondCall).toBeDefined();
    expect(firstCall![0]).toBe("/ether/api/library/import/arr");
    expect(JSON.parse(firstCall![1].body as string)).toEqual({
      type: "radarr",
      url: "http://radarr.test:7878",
      api_key: "radarr-key-123",
      quality_profile: "4k-hdr",
      queue_search: true,
      dry_run: true,
    });
    expect(JSON.parse(secondCall![1].body as string)).toEqual({
      type: "radarr",
      url: "http://radarr.test:7878",
      api_key: "radarr-key-123",
      quality_profile: "4k-hdr",
      queue_search: true,
      dry_run: false,
    });
  });

  it("opens the Sonarr drawer from the IntegrationAppCard grid and clears API key on close", async () => {
    const fetch = vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url.endsWith("/library/arr/sync")) {
        return jsonResponse({ sources: [], status: {} });
      }
      return jsonResponse({
        type: "sonarr",
        dry_run: false,
        fetched: 1,
        imported: 1,
        created: 1,
        updated: 0,
        episodes_imported: 10,
        episodes_monitored: 6,
        queued: 6,
        skipped_unmonitored: 0,
        skipped_missing_id: 0,
        items: [
          {
            catalog_key: 2000000000001396,
            media_type: "show",
            title: "Breaking Bad",
            year: 2008,
            tmdb_id: 1396,
            tvdb_id: 81189,
            created: true,
            episodes_total: 10,
            episodes_monitored: 6,
            queued: 6,
          },
        ],
      });
    });
    vi.stubGlobal("fetch", fetch);

    render(<ArrLibraryImportCards />);

    const sonarrCard = screen.getByRole("article", { name: "Sonarr" });
    fireEvent.click(within(sonarrCard).getByRole("button", { name: /Import shows/ }));

    const dialog = await screen.findByRole("dialog", { name: "Import from Sonarr or Radarr" });
    expect(within(dialog).getByLabelText("Server URL")).toHaveAttribute(
      "placeholder",
      "http://localhost:8989",
    );

    fireEvent.change(within(dialog).getByLabelText("Server URL"), {
      target: { value: "http://sonarr.test:8989" },
    });
    fireEvent.change(within(dialog).getByLabelText("API key"), {
      target: { value: "ephemeral-secret" },
    });
    fireEvent.click(within(dialog).getByRole("button", { name: "Import" }));

    await within(dialog).findByText("Breaking Bad (2008)");
    expect(within(dialog).getAllByText("6 monitored episodes").length).toBeGreaterThan(0);

    // Closing clears the ephemeral API key when reopened.
    fireEvent.click(within(dialog).getByRole("button", { name: "Cancel" }));
    await waitFor(() =>
      expect(screen.queryByRole("dialog", { name: "Import from Sonarr or Radarr" })).toBeNull(),
    );

    const radarrCard = screen.getByRole("article", { name: "Radarr" });
    fireEvent.click(within(radarrCard).getByRole("button", { name: /Import movies/ }));
    const reopened = await screen.findByRole("dialog", { name: "Import from Sonarr or Radarr" });
    expect(within(reopened).getByLabelText("API key")).toHaveValue("");
  });

  it("renders connected Sonarr and Radarr service cards with status, counts, Test, and Sync now", async () => {
    const fetch = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url.endsWith("/library/arr/sync") && (!init?.method || init.method === "GET")) {
        return jsonResponse({
          sources: [
            {
              id: "env-sonarr",
              type: "sonarr",
              name: "Sonarr",
              url: "http://sonarr.internal:8989",
              enabled: true,
              envManaged: true,
            },
            {
              id: "radarr-gui",
              type: "radarr",
              name: "Radarr",
              url: "http://radarr.internal:7878",
              enabled: true,
              envManaged: false,
            },
          ],
          status: {
            "env-sonarr": {
              id: "env-sonarr",
              type: "sonarr",
              last_success_at: "2026-12-01T09:00:00Z",
              last_imported: 12,
              last_episodes_imported: 140,
            },
            "radarr-gui": {
              id: "radarr-gui",
              type: "radarr",
              last_success_at: "2026-12-01T09:05:00Z",
              last_imported: 42,
            },
          },
        });
      }
      if (url.endsWith("/library/arr/sync/env-sonarr/test")) {
        return jsonResponse({
          ok: true,
          id: "env-sonarr",
          type: "sonarr",
          fetched: 12,
          imported: 12,
          episodes_imported: 140,
        });
      }
      if (url.endsWith("/library/arr/sync/env-sonarr/run")) {
        return jsonResponse({
          result: {
            type: "sonarr",
            dry_run: false,
            fetched: 13,
            imported: 13,
            created: 1,
            updated: 12,
            episodes_imported: 150,
            episodes_monitored: 150,
            queued: 1,
            skipped_unmonitored: 0,
            skipped_missing_id: 0,
            items: [],
          },
          status: {
            id: "env-sonarr",
            type: "sonarr",
            last_success_at: "2026-12-01T09:30:00Z",
            last_imported: 13,
            last_episodes_imported: 150,
          },
        });
      }
      return jsonResponse({});
    });
    vi.stubGlobal("fetch", fetch);

    render(<ArrLibraryImportCards />);

    await screen.findByText("Configured via environment");
    const sonarrCard = screen.getByRole("article", { name: "Sonarr" });
    expect(within(sonarrCard).getByText("Connected")).toBeInTheDocument();
    expect(within(sonarrCard).getByText("Configured via environment")).toBeInTheDocument();
    expect(within(sonarrCard).getByText("http://sonarr.internal:8989")).toBeInTheDocument();
    expect(within(sonarrCard).getByText(/12 shows/)).toBeInTheDocument();
    expect(within(sonarrCard).getByText(/140 episodes/)).toBeInTheDocument();
    expect(within(sonarrCard).queryByRole("switch")).toBeNull();

    const radarrCard = screen.getByRole("article", { name: "Radarr" });
    expect(within(radarrCard).getByText("Connected")).toBeInTheDocument();
    expect(within(radarrCard).queryByText("Configured via environment")).toBeNull();
    expect(within(radarrCard).getByText(/42 movies/)).toBeInTheDocument();
    expect(within(radarrCard).getByRole("switch")).toBeChecked();
    expect(within(radarrCard).getByRole("button", { name: /Edit/ })).toBeInTheDocument();

    // Test and Sync now actions on env-sonarr
    fireEvent.click(within(sonarrCard).getByRole("button", { name: "Test" }));
    await waitFor(() =>
      expect(fetch).toHaveBeenCalledWith(
        expect.stringContaining("/library/arr/sync/env-sonarr/test"),
        expect.objectContaining({ method: "POST" }),
      ),
    );

    fireEvent.click(within(sonarrCard).getByRole("button", { name: "Sync now" }));
    await within(sonarrCard).findByText(/13 shows/);
    expect(within(sonarrCard).getByText(/150 episodes/)).toBeInTheDocument();
  });

  it("surfaces server errors inline when the Arr server rejects the API key", async () => {
    const fetch = vi.fn(async () =>
      jsonResponse(
        { error: { code: "arr_auth", message: "The server rejected the API key." } },
        502,
      ),
    );
    vi.stubGlobal("fetch", fetch);

    const onClose = vi.fn();
    render(<ArrLibraryImportDrawer open onClose={onClose} defaultType="radarr" />);
    const dialog = await screen.findByRole("dialog", { name: "Import from Sonarr or Radarr" });

    fireEvent.change(within(dialog).getByLabelText("Server URL"), {
      target: { value: "http://radarr.test:7878" },
    });
    fireEvent.change(within(dialog).getByLabelText("API key"), {
      target: { value: "bad-key" },
    });
    fireEvent.click(within(dialog).getByRole("button", { name: "Import" }));

    const alert = await within(dialog).findByRole("alert");
    expect(alert).toHaveTextContent("The server rejected the API key.");
  });
});
