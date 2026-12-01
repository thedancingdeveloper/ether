import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { beforeEach, expect, it, vi } from "vitest";
import { AdminApiKeys } from "./AdminApiKeys";

const apiFetch = vi.hoisted(() => vi.fn());
vi.mock("../../lib/api", () => ({ apiFetch, errorMessage: String }));

beforeEach(() => {
  apiFetch.mockReset();
});

it("lists, generates (copy-once), and revokes admin API keys", async () => {
  apiFetch
    .mockResolvedValueOnce([])
    .mockResolvedValueOnce({
      token: "eth_adm_secret_value_once",
      tokenInfo: {
        id: 7,
        name: "Deploy bot",
        prefix: "eth_adm_secr",
        scope: "admin",
        createdAt: "2026-12-01T10:00:00Z",
      },
    })
    .mockResolvedValueOnce([
      {
        id: 7,
        name: "Deploy bot",
        prefix: "eth_adm_secr",
        scope: "admin",
        createdAt: "2026-12-01T10:00:00Z",
      },
    ])
    .mockResolvedValueOnce({ ok: true })
    .mockResolvedValueOnce([]);

  render(<AdminApiKeys />);

  expect(await screen.findByText("No admin API keys yet.")).toBeTruthy();

  fireEvent.change(screen.getByLabelText("Key name"), { target: { value: "Deploy bot" } });
  fireEvent.click(screen.getByRole("button", { name: "Generate key" }));

  expect(await screen.findByText("eth_adm_secret_value_once")).toBeTruthy();
  expect(await screen.findByText("Deploy bot")).toBeTruthy();

  fireEvent.click(screen.getByRole("button", { name: "Revoke" }));

  await waitFor(() =>
    expect(apiFetch).toHaveBeenCalledWith("/admin/tokens/7", { method: "DELETE" }),
  );
  expect(await screen.findByText("No admin API keys yet.")).toBeTruthy();
});
