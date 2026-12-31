import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it, vi } from "vitest";
import { Dialog } from "./Dialog";

describe("Dialog", () => {
  it("is a modal dialog named by its title, with focus moved inside", () => {
    render(
      <Dialog title="Add to a trip" onClose={() => {}}>
        <button type="button">First</button>
        <button type="button">Last</button>
      </Dialog>,
    );
    const d = screen.getByRole("dialog", { name: "Add to a trip" });
    expect(d).toHaveAttribute("aria-modal", "true");
    expect(d.contains(document.activeElement)).toBe(true);
  });

  it("keeps Tab and Shift+Tab inside", async () => {
    render(
      <>
        <button type="button">Outside</button>
        <Dialog title="T" onClose={() => {}}>
          <button type="button">First</button>
          <button type="button">Last</button>
        </Dialog>
      </>,
    );
    const first = screen.getByRole("button", { name: "First" });
    const last = screen.getByRole("button", { name: "Last" });
    last.focus();
    await userEvent.tab();
    expect(screen.getByRole("dialog").contains(document.activeElement)).toBe(true);
    first.focus();
    await userEvent.tab({ shift: true });
    expect(screen.getByRole("dialog").contains(document.activeElement)).toBe(true);
    expect(screen.getByRole("button", { name: "Outside" })).not.toHaveFocus();
  });

  it("closes on Escape and on the close button, and gives focus back", async () => {
    const onClose = vi.fn();
    render(
      <Dialog title="T" onClose={onClose}>
        <p>Body</p>
      </Dialog>,
    );
    await userEvent.keyboard("{Escape}");
    expect(onClose).toHaveBeenCalledTimes(1);
    await userEvent.click(screen.getByRole("button", { name: "Close" }));
    expect(onClose).toHaveBeenCalledTimes(2);
  });

  it("returns focus to the element that had it before it opened", () => {
    const opener = document.createElement("button");
    document.body.append(opener);
    opener.focus();
    const { unmount } = render(
      <Dialog title="T" onClose={() => {}}>
        <p>Body</p>
      </Dialog>,
    );
    unmount();
    expect(opener).toHaveFocus();
    opener.remove();
  });
});
