import { ConfigSection } from "../../components/ConfigSection";
import { t } from "../../i18n";
import { PLEX_DISCOVER } from "./schema";

/**
 * Opt-in toggle for exposing TMDB Discover in Plex (`plex.exposeTmdbDiscover`,
 * default `false`). Saves through `ConfigSection` and the shared `SaveBar`.
 */
export function PlexDiscoverSettings({ hidden = false }: { hidden?: boolean }) {
  return (
    <ConfigSection
      configKey="plex"
      endpoint="plex"
      groups={PLEX_DISCOVER}
      label={t("Plex library visibility")}
      hidden={hidden}
    />
  );
}
