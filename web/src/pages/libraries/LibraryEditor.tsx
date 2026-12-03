import { conditionsFromBrowse } from "./browser/RuleCondition";
import { compileQuery, readQuery } from "./browser/catalogQuery";
import { isRuleComplete } from "../../lib/rules";
import { sourceName, sourceLabel } from "./CatalogueSources";
import { Button, Checkbox, toast } from "@braedonsaunders/appkit-ui";
import { ArrowLeft, Check, ChevronRight, Layers, Plus, ListFilter, LibraryBig } from "lucide-react";
import { useId, useState, type ComponentProps, type ReactNode } from "react";
import { Link } from "react-router-dom";
import { Drawer } from "../../components/Drawer";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { Segmented } from "../../components/fields";
import { t, tn } from "../../i18n";
import { errorMessage } from "../../lib/api";
import { useAsync } from "../../lib/hooks";
import { librariesApi, type CatalogueSource, type CollectionSource, type Library } from "./api";
import { RulesPanel, type VisibilityRule } from "./browser/LibraryVisibility";
import { AddCatalogueSource, SourceIcon, sourceOwner } from "./CatalogueSources";
import { useStreamEvent } from "../../lib/stream";
import { LibraryMetadataSource } from "./LibraryMetadataSource";
import { SetupWizard } from "./SetupWizard";

function LibrarySourceRow({
  icon,
  title,
  description,
  ...control
}: {
  icon: ReactNode;
  title: string;
  description: string;
} & (
  | { onClick: () => void }
  | {
      checkbox: Pick<
        ComponentProps<typeof Checkbox>,
        "checked" | "disabled" | "onChange" | "className"
      >;
    }
)) {
  const titleId = useId();
  const descriptionId = useId();
  const disabled = "checkbox" in control && control.checkbox.disabled;
  const className = `flex w-full items-center gap-3 rounded-xl border border-border p-4 text-left focus-visible:ring-2 focus-visible:ring-ring/50 has-focus-visible:ring-2 has-focus-visible:ring-ring/50 ${
    disabled ? "opacity-50" : "cursor-pointer hover:bg-surface-hover"
  }`;
  const content = (
    <>
      <span className="grid size-5 shrink-0 place-items-center" aria-hidden>
        {icon}
      </span>
      <span className="min-w-0 flex-1">
        <span id={titleId} className="block font-medium">
          {title}
        </span>
        <span id={descriptionId} className="block truncate text-sm text-fg-muted">
          {description}
        </span>
      </span>
      {"checkbox" in control ? (
        <Checkbox
          {...control.checkbox}
          aria-labelledby={titleId}
          aria-describedby={descriptionId}
        />
      ) : null}
      <ChevronRight size={16} className="shrink-0 text-fg-muted" aria-hidden />
    </>
  );

  return "checkbox" in control ? (
    <label className={className}>{content}</label>
  ) : (
    <button
      type="button"
      className={`${className} focus-visible:outline-none`}
      aria-labelledby={titleId}
      aria-describedby={descriptionId}
      onClick={control.onClick}
    >
      {content}
    </button>
  );
}

/**
 * Create a library from the Libraries page: first choose where titles come
 * from (TMDB catalogue or an installed content-kind plugin), then either
 * add visible rules or walk the plugin's setup wizard.
 */
export function NewLibraryDrawer({
  onClose,
  onCreated,
  onPluginOpened,
}: {
  onClose: () => void;
  onCreated: (lib: Library) => void;
  onPluginOpened: (libId?: number) => void;
}) {
  const [step, setStep] = useState<
    "source" | "narrow" | "tmdb" | "all" | "collection" | { pluginId: string; libId?: number }
  >("source");
  const [arrSource, setArrSource] = useState<CatalogueSource | null>(null);
  const [selected, setSelected] = useState<string[]>([]);
  const [adding, setAdding] = useState(false);
  const [busy, setBusy] = useState(false);
  const registry = useAsync((signal) => librariesApi.catalogueSources(signal), []);
  useStreamEvent("plugins.changed", () => {
    void registry.reload();
  });
  const chosen = registry.data?.filter((source) => selected.includes(source.id)) ?? [];
  if (arrSource)
    return (
      <LibraryEditor
        initialName={arrSource.name}
        sources={[arrSource.id]}
        sourceNames={[sourceLabel(arrSource)]}
        allTitles
        seed={new URLSearchParams({ type: arrSource.mediaTypes[0] ?? "movie" })}
        onBack={() => setArrSource(null)}
        onClose={onClose}
        onCreated={onCreated}
      />
    );
  if (adding)
    return (
      <AddCatalogueSource onClose={() => setAdding(false)} onAdded={() => void registry.reload()} />
    );
  if (step === "tmdb" || step === "all")
    return (
      <LibraryEditor
        sources={selected}
        sourceNames={chosen.map(sourceLabel)}
        allTitles={step === "all"}
        seed={new URLSearchParams({ type: chosen[0]?.mediaTypes[0] ?? "movie" })}
        onBack={() => setStep("narrow")}
        onClose={onClose}
        onCreated={onCreated}
      />
    );
  if (step === "collection")
    return (
      <CollectionLibraryEditor
        onBack={() => setStep("source")}
        onClose={onClose}
        onCreated={onCreated}
      />
    );
  if (typeof step === "object")
    return <SetupWizard pluginId={step.pluginId} onClose={() => onPluginOpened(step.libId)} />;
  const next = async () => {
    const source = chosen[0];
    if (!source) return;
    if (source.group !== "plugin" || !source.pluginId) {
      setStep("narrow");
      return;
    }
    setBusy(true);
    try {
      const setup = await librariesApi.ensurePluginSetup(source.pluginId, source.kindKey);
      const libId = setup.libraries.find((lib) => lib.kindKey === source.kindKey)?.id;
      if (!setup.steps.length) {
        onPluginOpened(libId);
        return;
      }
      setStep({ pluginId: source.pluginId, libId });
    } catch (e) {
      toast.error(errorMessage(e));
    } finally {
      setBusy(false);
    }
  };
  const card =
    "flex w-full items-center gap-3 rounded-xl border border-border p-4 text-left hover:bg-surface-hover";
  return (
    <Drawer
      open
      onClose={onClose}
      title={t("New library")}
      size="lg"
      footer={
        <div className="flex items-center justify-between gap-3">
          {step === "narrow" ? (
            <Button variant="ghost" onClick={() => setStep("source")}>
              <ArrowLeft size={14} />
              {t("Back")}
            </Button>
          ) : (
            <span />
          )}
          <div className="flex gap-2">
            <Button variant="ghost" onClick={onClose}>
              {t("Cancel")}
            </Button>
            {step === "source" ? (
              <Button disabled={busy || !chosen.length} onClick={() => void next()}>
                {t("Continue")}
              </Button>
            ) : null}
          </div>
        </div>
      }
    >
      {step === "narrow" ? (
        <div className="space-y-3">
          <p className="font-medium">{t("What goes in it")}</p>
          <p className="text-sm text-fg-muted">{chosen.map(sourceLabel).join(", ")}</p>
          {[
            {
              key: "all" as const,
              label: tn(
                chosen.length,
                "Everything from this source",
                "Everything from these sources",
              ),
              description: tn(
                chosen.length,
                "Include every title this source provides.",
                "Include every title these sources provide.",
              ),
              icon: <LibraryBig size={20} />,
            },
            {
              key: "tmdb" as const,
              label: t("Add rules"),
              description: t("Narrow it with genres, years, ratings, or keywords."),
              icon: <ListFilter size={20} />,
            },
          ].map((option) => (
            <button
              key={option.key}
              type="button"
              className={card}
              onClick={() => setStep(option.key)}
            >
              {option.icon}
              <span>
                <span className="block font-medium">{option.label}</span>
                <span className="block text-sm text-fg-muted">{option.description}</span>
              </span>
            </button>
          ))}
        </div>
      ) : (
        <div className="space-y-2">
          <p className="pb-2 font-medium">{t("Where do titles come from?")}</p>
          <LibrarySourceRow
            icon={<Layers size={18} />}
            title={t("From a collection")}
            description={t("Choose a collection")}
            onClick={() => setStep("collection")}
          />
          {registry.loading && !registry.data ? <LoadingRows rows={2} /> : null}
          {registry.error ? (
            <ErrorPanel error={registry.error} onRetry={() => void registry.reload()} />
          ) : null}
          {(["arr", "builtin", "plugin"] as const).map((group) => {
            const rows = registry.data?.filter(
              (source) => (source.group === "stremio" ? "plugin" : source.group) === group,
            );
            if (!rows?.length) return null;
            return (
              <div key={group} className="space-y-2">
                <h3 className="pt-2 text-sm text-fg-muted">
                  {group === "arr"
                    ? t("Integrations")
                    : group === "builtin"
                      ? t("Included with Ether")
                      : t("Plugins")}
                </h3>
                {rows.map((source) => {
                  if (source.group === "arr")
                    return (
                      <LibrarySourceRow
                        key={source.id}
                        icon={<SourceIcon source={source} />}
                        title={sourceName(source)}
                        description={source.mediaTypes[0] === "show" ? t("TV shows") : t("Movies")}
                        onClick={() => setArrSource(source)}
                      />
                    );
                  const incompatible =
                    chosen.length > 0 &&
                    !selected.includes(source.id) &&
                    (chosen[0]?.group === "plugin" ||
                      source.group === "plugin" ||
                      chosen[0]?.mediaTypes[0] !== source.mediaTypes[0]);
                  return (
                    <LibrarySourceRow
                      key={source.id}
                      icon={<SourceIcon source={source} />}
                      title={sourceName(source)}
                      description={
                        incompatible
                          ? source.group === "plugin" || chosen[0]?.group === "plugin"
                            ? t("Plugin sources are used on their own.")
                            : t("Can't mix movies and TV shows.")
                          : sourceOwner(source)
                      }
                      checkbox={{
                        className: source.group === "plugin" ? "rounded-full" : undefined,
                        checked: selected.includes(source.id),
                        disabled: busy || incompatible,
                        onChange: (event) =>
                          setSelected(
                            event.target.checked
                              ? [...selected, source.id]
                              : selected.filter((id) => id !== source.id),
                          ),
                      }}
                    />
                  );
                })}
              </div>
            );
          })}
          <LibrarySourceRow
            icon={<Plus size={18} />}
            title={t("Add catalogue source")}
            description={t("Connect a Stremio add-on or plugin.")}
            onClick={() => setAdding(true)}
          />
        </div>
      )}
    </Drawer>
  );
}

/** Create a source library with the same visible rules editor used on its Rules tab. */
export function LibraryEditor({
  initialName,
  allTitles,
  sourceNames,
  sources,
  seed,
  onBack,
  onClose,
  onCreated,
}: {
  initialName?: string;
  sourceNames?: string[];
  allTitles?: boolean;
  sources?: string[];
  seed?: URLSearchParams;
  onBack?: () => void;
  onClose: () => void;
  onCreated: (lib: Library) => void;
}) {
  const [seededRules] = useState<VisibilityRule[]>(() => {
    const predicate = {
      ...compileQuery(readQuery(seed?.get("filters") ?? null), seed?.get("viewer") ?? ""),
      ...(seed?.get("genre") ? { genres: [seed.get("genre")] } : {}),
      ...(seed?.get("decade")
        ? { yearFrom: Number(seed.get("decade")), yearTo: Number(seed.get("decade")) + 9 }
        : {}),
      ...(seed?.get("q")?.trim() ? { query: seed.get("q")!.trim() } : {}),
    };
    // A type-only source choice is the full source pool. Only an actual
    // saved browse predicate needs an initial Show rule and a Hide default.
    const conditions = conditionsFromBrowse(predicate);
    if (allTitles || conditions.length === 0) return [];
    return [
      {
        name: "",
        action: "show",
        mediaType: seed?.get("type") === "show" ? "show" : "movie",
        match: "all",
        rules: conditions,
      },
    ];
  });
  const [rules, setRules] = useState(seededRules);
  const [fallback, setFallback] = useState(seededRules.length ? "hide" : "show");
  const [name, setName] = useState(initialName ?? "");
  const [type, setType] = useState(seed?.get("type") === "show" ? "show" : "movie");
  const [saving, setSaving] = useState(false);
  const [metadataSource, setMetadataSource] = useState("");
  const save = async () => {
    setSaving(true);
    try {
      const lib = await librariesApi.create(
        name.trim(),
        type,
        rules,
        fallback,
        undefined,
        sources,
        metadataSource || undefined,
      );
      toast.success(t("Library created"));
      onCreated(lib);
    } catch (e) {
      toast.error(errorMessage(e));
    } finally {
      setSaving(false);
    }
  };

  return (
    <Drawer
      open
      onClose={onClose}
      title={t("New library")}
      size="lg"
      footer={
        <div className="flex items-center justify-between gap-3">
          {onBack ? (
            <Button variant="ghost" size="sm" onClick={onBack}>
              <ArrowLeft size={14} /> {t("Back")}
            </Button>
          ) : (
            <span className="text-xs text-fg-muted">
              {t("Starts console-only. Turn on “Show in apps” in its Settings when ready.")}
            </span>
          )}
          <span className="flex gap-2">
            <Button variant="ghost" onClick={onClose}>
              {t("Cancel")}
            </Button>
            <Button
              disabled={
                saving || !name.trim() || !rules.every((r) => r.rules.every(isRuleComplete))
              }
              onClick={() => void save()}
            >
              {t("Create library")}
            </Button>
          </span>
        </div>
      }
    >
      <div className="flex flex-col gap-4">
        <label className="library-field">
          <span>{t("Library name")}</span>
          <input
            value={name}
            onChange={(e) => setName(e.target.value)}
            placeholder={t("Comedies the kids can watch")}
            aria-label={t("Library name")}
          />
        </label>
        {initialName === undefined ? (
          <label className="library-field">
            <span>{t("Details from")}</span>
            <LibraryMetadataSource
              mediaType={type}
              value={metadataSource}
              onChange={setMetadataSource}
              disabled={saving}
            />
          </label>
        ) : null}
        {allTitles && sourceNames?.length ? (
          <p className="text-sm text-fg-muted">
            {t("Titles from: {sources}", { sources: sourceNames.join(", ") })}
          </p>
        ) : null}
        {!allTitles ? (
          <>
            {sourceNames?.length ? (
              <p className="text-sm text-fg-muted">
                {t("Titles from: {sources}", { sources: sourceNames.join(", ") })}
              </p>
            ) : (
              <>
                {" "}
                <div className="library-field">
                  <span>{t("What goes in it")}</span>
                  <Segmented
                    ariaLabel={t("What goes in it")}
                    value={type}
                    onChange={
                      sources?.length
                        ? () => {}
                        : (next) => {
                            setType(next);
                            setMetadataSource("");
                            setRules(rules.map((rule) => ({ ...rule, mediaType: next })));
                          }
                    }
                    options={[
                      { value: "movie", label: t("Movies") },
                      { value: "show", label: t("TV shows") },
                    ]}
                  />
                </div>
              </>
            )}
            <RulesPanel
              sources={sources ?? [type === "show" ? "tmdb-tv" : "tmdb-movies"]}
              rules={rules}
              fallback={fallback}
              onRules={(next, nextFallback) => {
                setRules(next);
                if (nextFallback !== undefined) setFallback(nextFallback);
              }}
              onFallback={setFallback}
              region=""
              mediaType={type as "movie" | "show"}
            />
          </>
        ) : null}
      </div>
    </Drawer>
  );
}

/**
 * Create a library from one owner collection (an MDBList or Trakt list, a
 * smart rule, a hand-made list…): the library shows exactly that
 * collection's titles, typed movie or show like a filter library. New
 * libraries are console-only until "Show in apps" is turned on (§15.3).
 * The collection can change later; the library always follows it, and an
 * empty or deleted collection simply shows nothing.
 */
export function CollectionLibraryEditor({
  sourceIds,
  sourceNames,
  sourceType,
  collectionId: initialCollectionId,
  onBack,
  onClose,
  onCreated,
}: {
  sourceIds?: string[];
  sourceNames?: string[];
  sourceType?: string;
  collectionId?: number;
  onBack?: () => void;
  onClose: () => void;
  onCreated: (lib: Library) => void;
}) {
  const sources = useAsync((signal) => librariesApi.listCollectionSources(signal), []);
  const [name, setName] = useState("");
  const [collectionId, setCollectionId] = useState<number | null>(initialCollectionId ?? null);
  const [saving, setSaving] = useState(false);
  const [metadataSource, setMetadataSource] = useState("");

  const collections: CollectionSource[] = sources.data ?? [];
  const selected = collections.find((c) => c.id === collectionId) ?? null;
  // A typed library shows one media type; a mixed collection is offered as
  // movies (the catalogue browse keeps only movie members) but the owner
  // may switch to shows.
  const [type, setType] = useState<"movie" | "show">(
    sourceType === "show" || selected?.mediaType === "show" ? "show" : "movie",
  );
  const chooseCollection = (c: CollectionSource) => {
    setCollectionId(c.id);
    setMetadataSource("");
    setType(sourceType === "show" || (!sourceType && c.mediaType === "show") ? "show" : "movie");
    if (!name.trim()) setName(c.name);
  };

  const save = async () => {
    if (collectionId === null) return;
    setSaving(true);
    try {
      const lib = await librariesApi.createCollection(
        name.trim(),
        collectionId,
        type,
        undefined,
        sourceIds,
        metadataSource || undefined,
      );
      toast.success(t("Library created"));
      onCreated(lib);
    } catch (e) {
      toast.error(errorMessage(e));
    } finally {
      setSaving(false);
    }
  };

  return (
    <Drawer
      open
      onClose={onClose}
      title={t("New library from a collection")}
      size="lg"
      footer={
        <div className="flex items-center justify-between gap-3">
          {onBack ? (
            <Button variant="ghost" size="sm" onClick={onBack}>
              <ArrowLeft size={14} /> {t("Back")}
            </Button>
          ) : (
            <span className="text-xs text-fg-muted">
              {t("Starts console-only. Turn on “Show in apps” in its Settings when ready.")}
            </span>
          )}
          <span className="flex gap-2">
            <Button variant="ghost" onClick={onClose}>
              {t("Cancel")}
            </Button>
            <Button
              disabled={saving || collectionId === null || !name.trim()}
              onClick={() => void save()}
            >
              {t("Create library")}
            </Button>
          </span>
        </div>
      }
    >
      <div className="flex flex-col gap-4">
        {sources.loading && !sources.data ? <LoadingRows rows={3} /> : null}
        {sources.error ? (
          <ErrorPanel error={sources.error} onRetry={() => void sources.reload()} />
        ) : null}
        {!sources.loading && collections.length === 0 ? (
          <p className="text-sm text-fg-muted">
            <Link
              to="/collections"
              onClick={onClose}
              className="font-medium text-primary underline"
            >
              {t("Create a collection")}
            </Link>
          </p>
        ) : null}
        {collections.length > 0 ? (
          <div className="library-field">
            <span>{t("Collection")}</span>
            <div className="flex flex-col gap-1">
              {collections.map((c) => (
                <div
                  key={c.id}
                  role="button"
                  tabIndex={0}
                  onClick={() => chooseCollection(c)}
                  onKeyDown={(e) => {
                    if (e.key === "Enter" || e.key === " ") {
                      e.preventDefault();
                      chooseCollection(c);
                    }
                  }}
                  aria-current={c.id === collectionId ? "true" : undefined}
                  className={`flex cursor-pointer items-center gap-3 rounded-lg border p-3 text-left transition-colors ${
                    c.id === collectionId
                      ? "border-primary bg-surface-hover"
                      : "border-border hover:border-border-strong"
                  }`}
                >
                  <Layers size={16} className="shrink-0 text-fg-muted" aria-hidden />
                  <span className="min-w-0 flex-1">
                    <span className="block font-medium text-fg">{c.name}</span>
                    <span className="block text-sm text-fg-muted">
                      {tn(c.itemCount, "{count} title", "{count} titles")}
                    </span>
                  </span>
                  {c.id === collectionId ? (
                    <Check size={16} className="shrink-0 text-primary" aria-hidden />
                  ) : null}
                </div>
              ))}
            </div>
          </div>
        ) : null}
        <label className="library-field">
          <span>{t("Library name")}</span>
          <input
            value={name}
            onChange={(e) => setName(e.target.value)}
            placeholder={t("MDBList picks")}
            aria-label={t("Library name")}
          />
        </label>
        <label className="library-field">
          <span>{t("Details from")}</span>
          <LibraryMetadataSource
            mediaType={type}
            value={metadataSource}
            onChange={setMetadataSource}
            disabled={saving}
          />
        </label>
        {sourceNames?.length ? (
          <p className="text-sm text-fg-muted">
            {t("Titles from: {sources}", { sources: sourceNames.join(", ") })}
          </p>
        ) : (
          <>
            {" "}
            <div className="library-field">
              <span>{t("What goes in it")}</span>
              <Segmented
                ariaLabel={t("What goes in it")}
                value={type}
                onChange={(value) => {
                  if (sourceType) return;
                  setType(value);
                  setMetadataSource("");
                }}
                options={[
                  { value: "movie", label: t("Movies") },
                  { value: "show", label: t("TV shows") },
                ]}
              />
            </div>
          </>
        )}
        <p className="text-sm text-fg-muted">
          {t(
            "The library shows exactly this collection's titles and follows it as it changes. If the collection is deleted, the library simply shows nothing.",
          )}
        </p>
      </div>
    </Drawer>
  );
}
