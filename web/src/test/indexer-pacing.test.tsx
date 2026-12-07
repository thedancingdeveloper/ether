import { cleanup, fireEvent, screen, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";
import { calls, renderApp } from "./harness";

afterEach(cleanup);

const WAIT = { timeout: 4000 };

describe("Newznab indexer request pacing field", () => {
  it("saves maxRequestsPerMinute and reloads the saved value", async () => {
    const first = renderApp("/sources/indexers", {}, (server) => {
      server.state.config.indexers = [
        {
          id: "omg",
          name: "omgwtfnzbs",
          url: "https://api.omgwtfnzbs.org",
          apiKey: "secret",
          dailyLimit: 0,
          dailyGrabs: 0,
          priority: 1,
          enabled: true,
          movieCategories: null,
          tvCategories: null,
          protocol: "usenet",
        },
      ];
    });

    fireEvent.click(await screen.findByRole("button", { name: "Edit omgwtfnzbs" }, WAIT));
    fireEvent.click(await screen.findByRole("button", { name: "More options" }, WAIT));
    const input = (await screen.findByLabelText("Max requests per minute")) as HTMLInputElement;
    expect(input.value).toBe("0");
    expect(screen.getByText(/60 = 1 request per second; 0 = unlimited/i)).toBeVisible();

    fireEvent.change(input, { target: { value: "55" } });
    fireEvent.click(screen.getByRole("button", { name: "Save indexer" }));
    await waitFor(() => expect(calls(first.fake, "PUT", "/config/indexers")).toHaveLength(1), WAIT);
    expect(first.fake.state.config.indexers?.[0]?.maxRequestsPerMinute).toBe(55);

    cleanup();
    const saved = structuredClone(first.fake.state.config.indexers);
    renderApp("/sources/indexers", {}, (server) => {
      server.state.config.indexers = saved;
    });
    fireEvent.click(await screen.findByRole("button", { name: "Edit omgwtfnzbs" }, WAIT));
    fireEvent.click(await screen.findByRole("button", { name: "More options" }, WAIT));
    const reloaded = (await screen.findByLabelText("Max requests per minute")) as HTMLInputElement;
    expect(reloaded.value).toBe("55");
  });
});
