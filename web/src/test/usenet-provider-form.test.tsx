import { fireEvent, screen, waitFor, within } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import { calls, renderApp } from "./harness";

const WAIT = { timeout: 4000 };

describe("Sources › Usenet provider form", () => {
  it("exposes Connections directly when editing a provider and saves updates", async () => {
    const { fake } = renderApp("/sources/usenet");
    const editBtn = await screen.findByRole("button", { name: "Edit Primary news" }, WAIT);
    fireEvent.click(editBtn);

    const dialog = await screen.findByRole("dialog", {}, WAIT);
    const connInput = within(dialog).getByLabelText("Connections") as HTMLInputElement;
    expect(connInput).toBeVisible();
    expect(connInput.value).toBe(String(fake.state.config.usenet.providers?.[0]?.connections));

    fireEvent.change(connInput, { target: { value: "35" } });
    fireEvent.click(within(dialog).getByRole("button", { name: "Save" }));

    await waitFor(() => {
      const puts = calls(fake, "PUT", "/config/usenet");
      expect(puts.length).toBeGreaterThan(0);
      const body = puts.at(-1)?.body as { providers?: Array<{ connections?: number }> };
      expect(body.providers?.[0]?.connections).toBe(35);
    }, WAIT);
  });

  it("saves two servers with the same priority and labels the row as pooled", async () => {
    const { fake } = renderApp("/sources/usenet");
    expect(await screen.findByText(/^Priority 0 · /, undefined, WAIT)).toBeVisible();
    expect(screen.queryByText(/Pooled/)).toBeNull();

    fireEvent.click(await screen.findByRole("button", { name: "Add a Usenet provider" }, WAIT));
    const dialog = await screen.findByRole("dialog", {}, WAIT);
    fireEvent.change(within(dialog).getByLabelText("Name"), { target: { value: "Second news" } });
    fireEvent.change(within(dialog).getByLabelText("Host"), {
      target: { value: "news2.example.com" },
    });
    const priority = within(dialog).getByLabelText("Priority") as HTMLInputElement;
    expect(priority).toBeVisible();
    expect(priority.value).toBe("1");
    fireEvent.change(priority, { target: { value: "0" } });
    fireEvent.click(within(dialog).getByRole("button", { name: "Save" }));

    await waitFor(() => {
      const puts = calls(fake, "PUT", "/config/usenet");
      const body = puts.at(-1)?.body as {
        providers?: Array<{ name?: string; priority?: number; backfill?: boolean }>;
      };
      const regular = body.providers?.filter((p) => !p.backfill) ?? [];
      expect(regular.map((p) => p.priority)).toEqual([0, 0]);
    }, WAIT);
    expect((await screen.findAllByText(/^Priority 0 · Pooled/, undefined, WAIT)).length).toBe(2);
  });

  it("exposes Connections directly when adding a new provider", async () => {
    renderApp("/sources/usenet");
    const addBtn = await screen.findByRole("button", { name: "Add a Usenet provider" }, WAIT);
    fireEvent.click(addBtn);

    const dialog = await screen.findByRole("dialog", {}, WAIT);
    const connInput = within(dialog).getByLabelText("Connections") as HTMLInputElement;
    expect(connInput).toBeVisible();
    expect(connInput.value).toBe("20");
  });
});
