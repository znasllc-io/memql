import { MeliFailure, messageText, problem, type MeliMessage } from "../problems";
import { useState, type FormEvent } from "react";

import type { Question } from "./conversation";

/** The server's drawing as an image address. It is only ever an image source, never markup. */
function wireframeSrc(svg: string) {
  let binary = "";
  for (const byte of new TextEncoder().encode(svg))
    binary += String.fromCharCode(byte);
  return `data:image/svg+xml;base64,${btoa(binary)}`;
}

/** A temporary question within the original exchange. Suggested answers never
 * exclude the person's own words; submitting resumes the existing work. */
export function AskQuestion({
  question,
  onAnswer,
  reportNotice,
}: {
  question: Question;
  reportNotice?: (failure: MeliFailure) => void;
  onAnswer: (answer: Record<string, unknown>) => Promise<void>;
}) {
  const resumeLabel =
    question.resumeAnswer?.value === "abandon"
      ? "Stop saved work"
      : "Continue saved work";
  const options = Array.isArray(question.options) ? question.options : [];
  const layouts = question.presentation === "layouts";
  const [text, setText] = useState("");
  const [selected, setSelected] = useState<string[]>([]);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<MeliMessage>("");
  async function submit(event: FormEvent) {
    event.preventDefault();
    if (busy || (!question.resumeAnswer && !text.trim() && !selected.length))
      return;
    const answer =
      question.resumeAnswer ??
      (text.trim()
        ? { text: text.trim() }
        : question.kind === "multi"
          ? { values: selected }
          : { value: selected[0] });
    setBusy(true);
    setError("");
    try {
      await onAnswer(answer);
    } catch (error) {
      const failure = problem(error, "Meli couldn’t confirm your answer.");
      setError(failure);
      if (failure instanceof MeliFailure) reportNotice?.(failure);
    } finally {
      setBusy(false);
    }
  }
  return (
    <form
      className="meli-question"
      data-ask-question={question.id}
      onSubmit={submit}
      aria-label="Question from MemQL"
    >
      <p>{question.text}</p>
      {question.optional ? (
        <p>
          {question.continued
            ? "Work has continued. Your answer can still guide it."
            : "Optional. Work will continue after a short wait."}
        </p>
      ) : null}
      {options.length ? (
        <div
          className={
            layouts
              ? "meli-question-options meli-layouts"
              : "meli-question-options"
          }
          role="group"
          aria-label="Suggested answers"
        >
          {options.map((option) => (
            <button
              key={option.value}
              type="button"
              aria-pressed={selected.includes(option.value)}
              disabled={busy}
              onClick={() => {
                setText("");
                setSelected(
                  question.kind === "multi"
                    ? selected.includes(option.value)
                      ? selected.filter((value) => value !== option.value)
                      : [...selected, option.value]
                    : [option.value],
                );
              }}
            >
              {layouts ? (
                <>
                  <span className="meli-layout-mat">
                    {option.wireframe ? (
                      <img src={wireframeSrc(option.wireframe)} alt="" />
                    ) : null}
                  </span>
                  <span className="meli-layout-name">{option.label}</span>
                </>
              ) : (
                option.label
              )}
            </button>
          ))}
        </div>
      ) : null}
      <div className="meli-question-input">
        {!question.choiceOnly ? (
          <textarea
            aria-label="Your answer"
            placeholder="Your answer"
            maxLength={8000}
            rows={2}
            value={text}
            disabled={busy}
            onChange={(event) => {
              setText(event.target.value);
              setSelected([]);
            }}
          />
        ) : null}
        <button
          type="submit"
          className="meli-submit"
          title={question.resumeAnswer ? resumeLabel : "Send answer"}
          aria-label={
            busy
              ? "Sending answer"
              : question.resumeAnswer
                ? resumeLabel
                : "Send answer"
          }
          disabled={
            busy || (!question.resumeAnswer && !text.trim() && !selected.length)
          }
        >
          Send
        </button>
      </div>
      {error ? <p role="alert">{messageText(error)}</p> : null}
    </form>
  );
}
