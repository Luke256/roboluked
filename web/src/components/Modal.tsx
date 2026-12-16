import { Show, onSettled, useContext } from "solid-js";
import type { JSX } from "@solidjs/web";
import { AppContext } from "../lib/appState.tsx";

export function Modal(props: {
  open: boolean;
  title: string;
  onClose: () => void;
  wide?: boolean;
  footer?: JSX.Element;
  children?: JSX.Element;
}) {
  onSettled(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape" && props.open) props.onClose();
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  });

  return (
    <Show when={props.open}>
      <div
        class="modal-backdrop"
        onClick={(e) => {
          if (e.target === e.currentTarget) props.onClose();
        }}
      >
        <div class={["modal", { "modal-wide": props.wide }]} role="dialog" aria-modal="true">
          <div class="modal-header">
            <h3>{props.title}</h3>
            <button
              type="button"
              class="icon-btn"
              aria-label="閉じる"
              onClick={() => props.onClose()}
            >
              ✕
            </button>
          </div>
          <div class="modal-body">{props.children}</div>
          <Show when={props.footer}>
            <div class="modal-footer">{props.footer}</div>
          </Show>
        </div>
      </div>
    </Show>
  );
}

export function ConfirmModalHost() {
  const app = useContext(AppContext);

  return (
    <Show when={app.confirmState()}>
      {(st) => (
        <Modal
          open={true}
          title={st().title}
          onClose={() => app.closeConfirm(false)}
          footer={
            <>
              <button
                type="button"
                class="btn btn-secondary"
                onClick={() => app.closeConfirm(false)}
              >
                キャンセル
              </button>
              <button
                type="button"
                class={["btn", st().danger ? "btn-danger" : "btn-primary"]}
                onClick={() => app.closeConfirm(true)}
              >
                {st().confirmLabel}
              </button>
            </>
          }
        >
          <p style={{ margin: 0, "white-space": "pre-wrap" }}>{st().message}</p>
        </Modal>
      )}
    </Show>
  );
}
