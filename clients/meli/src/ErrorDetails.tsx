import { useId, useLayoutEffect, useRef, useState } from "react";
import { MeliFailure, messageText, type MeliMessage } from "./problems";

export function ErrorDetails({ failure, close, id }: {
  failure: MeliFailure;
  close: () => void;
  id?: string;
}) {
  const title = useId();
  const region = useRef<HTMLElement>(null);
  useLayoutEffect(() => { region.current?.focus({ preventScroll: true }); }, []);
  return (
    <section id={id} ref={region} className="support-details" aria-labelledby={title} tabIndex={-1}
      onKeyDown={event => {
        if (event.key !== "Escape") return;
        event.preventDefault();
        event.stopPropagation();
        close();
      }}>
      <h2 id={title}>Error details</h2>
      <p>{failure.message}</p>
      {failure.errorId ? (
        <>
          <p>Contact Meli support and share this reference.</p>
          <p>Support reference <code>{failure.errorId}</code></p>
        </>
      ) : (
        <p>Contact Meli support and tell them what you were doing when this happened.</p>
      )}
      <button type="button" onClick={close}>Close</button>
    </section>
  );
}

export function ErrorNotice({ value }: { value: MeliMessage }) {
  const [open, setOpen] = useState<MeliFailure>();
  const trigger = useRef<HTMLButtonElement>(null);
  const id = useId();
  const expanded = !!open && open === value;
  function close() {
    setOpen(undefined);
    trigger.current?.focus({ preventScroll: true });
  }
  return (
    <>
      <p role="alert">{messageText(value)}</p>
      {value instanceof MeliFailure && (
        <button type="button" ref={trigger} aria-controls={id} aria-expanded={expanded}
          onClick={() => expanded ? close() : setOpen(value)}>Error details</button>
      )}
      {expanded && <ErrorDetails id={id} failure={open} close={close} />}
    </>
  );
}
