import { Toaster } from "@braedonsaunders/appkit-ui";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, Route, Routes } from "react-router-dom";
import { afterEach, expect, it, vi } from "vitest";
import { createFakeServer } from "../mock/server";
import LiveTV from "../pages/livetv/LiveTV";
import { GuideTabsDrawer } from "../pages/livetv/SourceGroups";
import { ManageOwnerGroupsDrawer } from "../pages/livetv/OwnerGroupDrawer";
import { MAX_OWNER_GROUPS, type Source } from "../pages/livetv/model";
import { calls } from "./harness";

afterEach(() => vi.unstubAllGlobals());

it("selects a playlist's provider groups and submits one batch with auto-add", async () => {
  const fake = createFakeServer();
  vi.stubGlobal("fetch", fake.fetch);
  const user = userEvent.setup();
  render(
    <MemoryRouter initialEntries={["/livetv/channels"]}>
      <Routes>
        <Route path="/livetv/:tab?" element={<LiveTV />} />
      </Routes>
      <Toaster />
    </MemoryRouter>,
  );
  await user.click(await screen.findByRole("button", { name: "Add as guide tabs" }));
  await screen.findByRole("dialog", { name: "Add as guide tabs" });
  const getDrawer = () => within(screen.getByRole("dialog", { name: "Add as guide tabs" }));
  await user.selectOptions(
    getDrawer().getByRole("combobox", { name: "Playlist source" }),
    "demo-xtream",
  );
  const drawer = getDrawer();
  const search = drawer.getByRole("searchbox", { name: "Find a group" });
  await user.type(search, "EVENTS |");
  await user.click(drawer.getByRole("button", { name: "Select all" }));
  expect(drawer.getByText("2 selected")).toBeVisible();
  await user.click(
    drawer.getByRole("checkbox", { name: "Also add groups this playlist adds later" }),
  );
  await user.click(drawer.getByRole("button", { name: "Add as guide tabs" }));

  await waitFor(() => {
    expect(calls(fake, "POST", "/livetv/groups/guide-tabs").map((call) => call.body)).toEqual([
      { sourceId: "demo-xtream", names: ["EVENTS | PPV", "EVENTS | Live Sports"], autoAdd: true },
    ]);
  });
  expect(await screen.findByText("2 added · 0 skipped")).toBeVisible();

  await user.click(screen.getByRole("button", { name: "Add as guide tabs" }));
  await user.selectOptions(
    getDrawer().getByRole("combobox", { name: "Playlist source" }),
    "demo-xtream",
  );
  const reopened = getDrawer();
  expect(reopened.getAllByText("Already added")).toHaveLength(2);
  expect(
    reopened.getByRole("checkbox", { name: "Also add groups this playlist adds later" }),
  ).toBeChecked();
});

it("blocks the whole selection when it exceeds the owner group cap", async () => {
  const user = userEvent.setup();
  const source: Source = {
    id: "feed",
    name: "Summer playlist",
    updatedAt: "",
    groups: [
      { name: "News", channels: 10 },
      { name: "Sports", channels: 20 },
      { name: "Kids", channels: 2 },
    ],
  };
  const onAdd = vi.fn().mockResolvedValue(true);
  render(
    <GuideTabsDrawer
      source={source}
      sources={[source]}
      linked={new Set(["news"])}
      ownerGroupCount={MAX_OWNER_GROUPS - 1}
      busy={false}
      onSource={vi.fn()}
      onClose={vi.fn()}
      onAdd={onAdd}
    />,
  );
  await user.click(screen.getByRole("button", { name: "Select all" }));
  expect(screen.getByRole("status")).toHaveTextContent("Space for 1 more");
  expect(screen.getByRole("button", { name: "Add as guide tabs" })).toBeDisabled();
  expect(onAdd).not.toHaveBeenCalled();
  await user.click(screen.getByRole("checkbox", { name: /Kids/ }));
  await user.click(screen.getByRole("button", { name: "Add as guide tabs" }));
  expect(onAdd).toHaveBeenCalledWith({
    sourceId: "feed",
    names: ["News", "Sports"],
    autoAdd: undefined,
  });
});

it("moves multiple owner groups together with one bulk action", async () => {
  const user = userEvent.setup();
  const onApply = vi.fn().mockResolvedValue(true);
  render(
    <ManageOwnerGroupsDrawer
      groups={[
        { id: "one", name: "News", groups: [] },
        { id: "two", name: "Sports", groups: [] },
      ]}
      busy={false}
      onClose={vi.fn()}
      onApply={onApply}
    />,
  );
  await user.click(screen.getByRole("button", { name: "Select all" }));
  await user.click(screen.getByRole("button", { name: "Move to bottom" }));
  expect(onApply).toHaveBeenCalledExactlyOnceWith({
    ids: ["one", "two"],
    action: "bottom",
    app: undefined,
  });
});
