import { useEffect, useRef, useState } from "react";
import { MeliFailure, messageText, type MeliMessage } from "./problems";

export function ErrorDetails({
  failure,
  close,
}: {
  failure: MeliFailure;
  close: () => void;
}) {
  const dialog = useRef<HTMLDialogElement>(null);
  useEffect(() => {
    const node = dialog.current!;
    const opener = document.activeElement;
    node.showModal();
    return () => {
      node.close();
      if (opener instanceof HTMLElement && opener.isConnected)
        opener.focus({ preventScroll: true });
    };
  }, []);
  return (
    <dialog
      ref={dialog}
      aria-label="Error details"
      className="native-dialog"
      onClose={close}
    >
      <h2>Error details</h2>
      <p>{failure.message}</p>
      {failure.errorId ? (
        <>
          <p>Contact Meli support and share this reference.</p>
          <p>
            Support reference <code>{failure.errorId}</code>
          </p>
        </>
      ) : (
        <p>
          Contact Meli support and tell them what you were doing when this
          happened.
        </p>
      )}
      <button type="button" onClick={close}>
        Close
      </button>
    </dialog>
  );
}

export function ErrorNotice({ value }: { value: MeliMessage }) {
  const [open, setOpen] = useState<MeliFailure>();
  return (
    <>
      <p role="alert">{messageText(value)}</p>
      {value instanceof MeliFailure && (
        <button type="button" onClick={() => setOpen(value)}>
          Error details
        </button>
      )}
      {open && open === value && (
        <ErrorDetails failure={open} close={() => setOpen(undefined)} />
      )}
    </>
  );
}
