import { Button } from "@braedonsaunders/appkit-ui";
import { Gamepad2, LoaderCircle, Maximize, X } from "lucide-react";
import { useEffect, useRef, useState } from "react";
import { createPortal } from "react-dom";
import { t } from "../../i18n";
import { API_BASE, ApiError, apiBlob, errorMessage } from "../../lib/api";
import { librariesApi, type ClientLaunch } from "./api";

type Phase = "preparing" | "starting" | "ready";

export function PluginClientPlayer({
  libraryId,
  itemRef,
  title,
  muted,
  onClose,
}: {
  libraryId: number;
  itemRef: string;
  title: string;
  muted: boolean;
  onClose: () => void;
}) {
  const frame = useRef<HTMLIFrameElement>(null);
  const surface = useRef<HTMLElement>(null);
  const nonce = useRef("");
  const counter = useRef(0);
  const initialized = useRef(false);
  const [launch, setLaunch] = useState<ClientLaunch>();
  const [phase, setPhase] = useState<Phase>("preparing");
  const [error, setError] = useState("");
  const [attempt, setAttempt] = useState(0);
  const [pairing, setPairing] = useState("");
  const [qr, setQR] = useState("");
  const [phoneSlot, setPhoneSlot] = useState(0);

  function send(type: string, payload?: unknown) {
    frame.current?.contentWindow?.postMessage(
      JSON.stringify({
        protocol: "ether.games",
        version: 1,
        type,
        id: String(++counter.current),
        nonce: nonce.current,
        payload,
      }),
      "*",
    );
  }

  useEffect(() => {
    const controller = new AbortController();
    let timer: number | undefined;
    initialized.current = false;
    nonce.current = Array.from(crypto.getRandomValues(new Uint8Array(16)), (n) =>
      n.toString(16).padStart(2, "0"),
    ).join("");
    async function start() {
      try {
        const result = await librariesApi.launch(libraryId, itemRef, controller.signal);
        const url = new URL(result.runtime.playerUrl);
        if (
          url.origin !== window.location.origin ||
          !/\/vela\/v0\/launch\/[a-f0-9]{48}\/player\/$/.test(url.pathname)
        ) {
          throw new Error(t("The player address is invalid."));
        }
        if (!controller.signal.aborted) {
          setLaunch(result);
          setPhase("starting");
        }
      } catch (failure) {
        if (controller.signal.aborted) return;
        if (failure instanceof ApiError && failure.status === 503 && failure.code === "preparing") {
          timer = window.setTimeout(() => void start(), 2500);
        } else {
          setError(errorMessage(failure));
        }
      }
    }
    void start();
    return () => {
      controller.abort();
      window.clearTimeout(timer);
    };
  }, [attempt, libraryId, itemRef]);

  useEffect(() => {
    function receive(event: MessageEvent) {
      if (
        event.source !== frame.current?.contentWindow ||
        event.origin !== "null" ||
        typeof event.data !== "string"
      )
        return;
      let message;
      try {
        message = JSON.parse(event.data);
      } catch {
        return;
      }
      if (message?.protocol !== "ether.games" || message.version !== 1) return;
      if (message.type === "hello") {
        if (!initialized.current) {
          initialized.current = true;
          send("init", { muted });
        }
        return;
      }
      if (message.nonce !== nonce.current) return;
      if (message.type === "ready") {
        setPhase("ready");
        frame.current?.focus();
      } else if (message.type === "error") {
        setError(
          typeof message.payload?.message === "string"
            ? message.payload.message
            : t("The player could not complete the action."),
        );
      } else if (message.type === "quit") {
        onClose();
      } else if (message.type === "controllerReserved") {
        try {
          const url = new URL(message.payload.url);
          if (
            url.origin === window.location.origin &&
            /\/vela\/v0\/pad\/[a-f0-9]{48}\/?$/.test(url.pathname) &&
            !url.search &&
            !url.hash &&
            !url.username &&
            !url.password
          )
            setPairing(url.href);
        } catch {
          /* Ignore an invalid pairing address. */
        }
      } else if (message.type === "controllerJoined") {
        setPhoneSlot(message.payload.slot);
        setPairing("");
      } else if (message.type === "controllerLeft") {
        setPhoneSlot(0);
        setPairing("");
      }
    }
    window.addEventListener("message", receive);
    return () => window.removeEventListener("message", receive);
  }, [muted, onClose]);

  useEffect(() => {
    if (!pairing) return;
    const controller = new AbortController();
    let objectURL = "";
    void apiBlob(`${API_BASE}/frontends/qr?url=${encodeURIComponent(pairing)}`, controller.signal)
      .then((blob) => {
        if (!controller.signal.aborted) {
          objectURL = URL.createObjectURL(blob);
          setQR(objectURL);
        }
      })
      .catch((failure) => {
        if (!controller.signal.aborted) setError(errorMessage(failure));
      });
    const expiry = window.setTimeout(() => setPairing(""), 120000);
    return () => {
      controller.abort();
      window.clearTimeout(expiry);
      if (objectURL) URL.revokeObjectURL(objectURL);
      setQR("");
    };
  }, [pairing]);

  function close() {
    if (phase === "ready" && !error) send("quit");
    else onClose();
  }

  return createPortal(
    <section
      ref={surface}
      role="dialog"
      aria-modal="true"
      aria-label={title}
      className="fixed inset-0 z-[140] flex flex-col overflow-auto bg-[#0d1018] text-white"
    >
      <header className="flex min-h-16 flex-wrap items-center justify-between gap-3 border-b border-white/10 bg-[#151923] px-4 py-3 sm:px-7">
        <div className="flex min-w-0 items-center gap-3">
          <div className="grid size-9 shrink-0 place-items-center rounded-lg bg-indigo-400/15 text-indigo-200">
            <Gamepad2 size={19} aria-hidden />
          </div>
          <h2 className="truncate text-lg font-semibold">{title}</h2>
        </div>
        <div className="flex items-center gap-2">
          {phase === "ready" && (launch?.controller.players ?? 1) > 1 ? (
            <Button
              variant="outline"
              onClick={() =>
                send(phoneSlot || pairing ? "revokeController" : "reserveController", { slot: 2 })
              }
            >
              <Gamepad2 size={17} aria-hidden />
              {phoneSlot
                ? t("Disconnect player 2")
                : pairing
                  ? t("Cancel pairing")
                  : t("Add phone controller")}
            </Button>
          ) : null}
          <Button
            variant="ghost"
            size="icon"
            aria-label={t("Full screen")}
            onClick={() => void surface.current?.requestFullscreen?.().catch(() => {})}
          >
            <Maximize size={19} aria-hidden />
          </Button>
          <Button variant="ghost" size="icon" aria-label={t("Close player")} onClick={close}>
            <X size={21} aria-hidden />
          </Button>
        </div>
      </header>
      <div className="relative flex min-h-[300px] flex-1 items-center justify-center bg-black">
        {launch ? (
          <iframe
            ref={frame}
            title={title}
            src={launch.runtime.playerUrl}
            sandbox="allow-scripts"
            referrerPolicy="no-referrer"
            className="absolute inset-0 size-full border-0"
          />
        ) : null}
        {phase !== "ready" && !error ? (
          <div
            role="status"
            className="relative grid justify-items-center gap-4 text-sm text-slate-300"
          >
            <LoaderCircle size={26} className="animate-spin text-indigo-300" aria-hidden />
            {phase === "preparing" ? t("Preparing game files") : t("Starting game")}
          </div>
        ) : null}
        {error ? (
          <div
            role="alert"
            className="absolute bottom-6 left-1/2 w-[min(90%,440px)] -translate-x-1/2 rounded-xl border border-white/15 bg-[#171b27] p-4 shadow-xl"
          >
            <p className="mb-3 text-sm">{error}</p>
            {phase === "ready" ? (
              <Button variant="outline" onClick={() => setError("")}>
                {t("Dismiss")}
              </Button>
            ) : (
              <Button
                onClick={() => {
                  setLaunch(undefined);
                  setError("");
                  setPhase("preparing");
                  setAttempt((value) => value + 1);
                }}
              >
                {t("Try again")}
              </Button>
            )}
          </div>
        ) : null}
        {pairing ? (
          <aside
            aria-label={t("Pair a phone controller")}
            className="absolute right-4 top-4 w-64 max-w-[90%] rounded-2xl border border-white/15 bg-[#181e2d] p-5 shadow-2xl sm:right-6 sm:top-6"
          >
            <h3 className="text-base font-semibold">{t("Player 2")}</h3>
            <p className="mb-4 mt-1 text-sm leading-relaxed text-slate-300">
              {t("Scan with your phone to join the game.")}
            </p>
            {qr ? (
              <img
                src={qr}
                alt={t("Player 2 pairing QR code")}
                className="mx-auto aspect-square w-full rounded-lg bg-white"
              />
            ) : (
              <div className="grid aspect-square place-items-center rounded-lg bg-white/5">
                <LoaderCircle className="animate-spin" aria-label={t("Loading")} />
              </div>
            )}
            <a
              href={pairing}
              target="_blank"
              rel="noreferrer"
              className="mt-4 inline-block text-sm font-medium text-indigo-200 underline"
            >
              {t("Open controller link")}
            </a>
          </aside>
        ) : null}
      </div>
    </section>,
    document.body,
  );
}
