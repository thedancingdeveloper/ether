import { cleanup, fireEvent, screen, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";
import { calls, renderApp } from "./harness";

afterEach(cleanup);

const WAIT = { timeout: 4000 };

function seed(optional: boolean) {
  return (server: Parameters<NonNullable<Parameters<typeof renderApp>[2]>>[0]) => {
    server.state.config.indexers = [
      {
        id: "geek",
        name: "NZBgeek",
        url: "https://api.nzbgeek.example",
        apiKey: "secret",
        dailyLimit: 100,
        dailyGrabs: 0,
        priority: 1,
        enabled: true,
        movieCategories: null,
        tvCategories: null,
        protocol: "usenet",
        ...(optional ? { optional: true } : {}),
      },
    ];
  };
}

describe("Optional indexer", () => {
  it("shows an Optional badge on an optional indexer", async () => {
    renderApp("/sources/indexers", {}, seed(true));
    await screen.findByRole("button", { name: "Edit NZBgeek" }, WAIT);
    expect(screen.getByText("Optional")).toBeInTheDocument();
  });

  it("shows no badge on a mandatory indexer", async () => {
    renderApp("/sources/indexers", {}, seed(false));
    await screen.findByRole("button", { name: "Edit NZBgeek" }, WAIT);
    expect(screen.queryByText("Optional")).not.toBeInTheDocument();
  });

  it("saves the toggle as optional and clears it again", async () => {
    const first = renderApp("/sources/indexers", {}, seed(false));
    fireEvent.click(await screen.findByRole("button", { name: "Edit NZBgeek" }, WAIT));
    fireEvent.click(await screen.findByRole("button", { name: "More options" }, WAIT));

    const toggle = (await screen.findByLabelText("Optional indexer")) as HTMLInputElement;
    expect(toggle.checked).toBe(false);
    expect(screen.getByText(/carries on with your other indexers/i)).toBeVisible();
    fireEvent.click(toggle);
    fireEvent.click(screen.getByRole("button", { name: "Save indexer" }));

    await waitFor(() => expect(calls(first.fake, "PUT", "/config/indexers")).toHaveLength(1), WAIT);
    expect(first.fake.state.config.indexers?.[0]?.optional).toBe(true);

    cleanup();
    const savedIndexers = structuredClone(first.fake.state.config.indexers);
    const second = renderApp("/sources/indexers", {}, (server) => {
      server.state.config.indexers = savedIndexers;
    });
    fireEvent.click(await screen.findByRole("button", { name: "Edit NZBgeek" }, WAIT));
    fireEvent.click(await screen.findByRole("button", { name: "More options" }, WAIT));
    const reloaded = (await screen.findByLabelText("Optional indexer")) as HTMLInputElement;
    expect(reloaded.checked).toBe(true);
    fireEvent.click(reloaded);
    fireEvent.click(screen.getByRole("button", { name: "Save indexer" }));
    await waitFor(
      () => expect(calls(second.fake, "PUT", "/config/indexers")).toHaveLength(1),
      WAIT,
    );
    expect(second.fake.state.config.indexers?.[0]?.optional).toBeUndefined();
  });
});
