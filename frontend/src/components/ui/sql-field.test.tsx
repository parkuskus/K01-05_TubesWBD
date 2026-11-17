import { cleanup, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, expect, it, vi } from "vitest";
import { SqlField } from "./sql-field";

afterEach(cleanup);
it("resizes long SQL with keyboard controls without submitting or changing its value", async () => {
  const submit = vi.fn((event) => event.preventDefault());
  const sql = "SELECT '" + "long value ".repeat(1000) + "';";
  render(
    <form onSubmit={submit}>
      <SqlField id="sql-up" label="SQL up" defaultValue={sql} error="Periksa SQL" />
    </form>,
  );
  const editor = screen.getByLabelText("SQL up") as HTMLTextAreaElement;
  const user = userEvent.setup();
  await user.tab();
  expect(document.activeElement).toBe(
    screen.getByRole("button", { name: "Kurangi tinggi SQL up" }),
  );
  await user.tab();
  expect(document.activeElement).toBe(screen.getByRole("button", { name: "Tambah tinggi SQL up" }));
  await user.keyboard("{Enter}");
  expect(editor.style.height).toBe("272px");
  expect(editor.value).toBe(sql);
  expect(editor.getAttribute("aria-describedby")).toBe("sql-up-description");
  expect(submit).not.toHaveBeenCalled();
  await user.click(screen.getByRole("button", { name: "Kurangi tinggi SQL up" }));
  expect(editor.style.height).toBe("160px");
});

it("allows read-only SQL inspection to be enlarged", async () => {
  render(<SqlField id="history" label="SQL committed" value="SELECT 1" readOnly />);
  await userEvent.click(screen.getByRole("button", { name: "Tambah tinggi SQL committed" }));
  expect((screen.getByLabelText("SQL committed") as HTMLTextAreaElement).style.height).toBe(
    "272px",
  );
});
