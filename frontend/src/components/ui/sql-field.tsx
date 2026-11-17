"use client";

import { useRef, useState, type ComponentProps } from "react";
import { Minus, Plus } from "lucide-react";
import { Button } from "./button";
import { cx } from "@/lib/utils";

export function SqlField({
  id,
  label,
  hint,
  error,
  className,
  style,
  disabled,
  ...props
}: ComponentProps<"textarea"> & { id: string; label: string; hint?: string; error?: string }) {
  const description = error || hint;
  const textarea = useRef<HTMLTextAreaElement>(null);
  const [height, setHeight] = useState<number>();
  function resize(delta: number) {
    const current = textarea.current?.getBoundingClientRect().height || height || 160;
    setHeight(Math.max(160, Math.min(800, current + delta)));
  }
  return (
    <div className="grid min-w-0 gap-2">
      <div className="flex min-w-0 flex-wrap items-center justify-between gap-2">
        <label htmlFor={id} className="text-sm font-medium [overflow-wrap:anywhere]">
          {label}
        </label>
        <div role="group" aria-label={`Tinggi ${label}`} className="flex gap-1">
          <Button
            type="button"
            variant="ghost"
            size="icon"
            aria-label={`Kurangi tinggi ${label}`}
            aria-controls={id}
            disabled={disabled}
            onClick={() => resize(-112)}
          >
            <Minus aria-hidden="true" />
          </Button>
          <Button
            type="button"
            variant="ghost"
            size="icon"
            aria-label={`Tambah tinggi ${label}`}
            aria-controls={id}
            disabled={disabled}
            onClick={() => resize(112)}
          >
            <Plus aria-hidden="true" />
          </Button>
        </div>
      </div>
      <textarea
        {...props}
        ref={textarea}
        id={id}
        disabled={disabled}
        wrap="off"
        spellCheck={false}
        autoCapitalize="off"
        autoCorrect="off"
        aria-invalid={error ? true : undefined}
        aria-describedby={description ? `${id}-description` : undefined}
        style={{ ...style, ...(height === undefined ? {} : { height }) }}
        className={cx(
          "min-h-40 w-full min-w-0 resize-y overflow-auto rounded-md border bg-ground p-4 font-mono text-base leading-7 text-ink sm:text-sm",
          error ? "border-danger" : "border-control-border",
          className,
        )}
      />
      {description && (
        <p
          id={`${id}-description`}
          className={cx("text-xs leading-relaxed", error ? "text-danger" : "text-ink-secondary")}
        >
          {description}
        </p>
      )}
    </div>
  );
}
