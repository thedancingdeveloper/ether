import { fireEvent, render, screen } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import { TmdbCatalogueSettings } from "./TmdbCatalogueSettings";

vi.mock("../../lib/api", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../../lib/api")>();
  return {
    ...actual,
    apiFetch: vi.fn().mockResolvedValue({ value: null }),
  };
});

it("renders and toggles default TMDB Movies and TV Shows library disable switches", () => {
  const onChange = vi.fn();
  render(
    <TmdbCatalogueSettings
      draft={{
        tmdbKey: "",
        language: "en-US",
        region: "US",
        refreshInterval: "24h",
        minPopularity: 5,
        minVotes: 100,
        disableDefaultMoviesLibrary: false,
        disableDefaultShowsLibrary: false,
      }}
      onChange={onChange}
      errors={{}}
      bundled={true}
      disabled={false}
      active={false}
      configured={true}
    />,
  );

  expect(screen.getByText("Default TMDB libraries")).toBeTruthy();

  const moviesToggle = screen.getByRole("switch", { name: "Disable default Movies library" });
  const showsToggle = screen.getByRole("switch", { name: "Disable default TV Shows library" });

  fireEvent.click(moviesToggle);
  expect(onChange).toHaveBeenCalledWith(
    expect.objectContaining({ disableDefaultMoviesLibrary: true }),
  );

  fireEvent.click(showsToggle);
  expect(onChange).toHaveBeenCalledWith(
    expect.objectContaining({ disableDefaultShowsLibrary: true }),
  );
});
