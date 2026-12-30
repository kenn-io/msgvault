import { render, screen } from "@testing-library/svelte";
import { describe, expect, it, vi } from "vitest";
import { tick } from "svelte";
import { createAPIClient } from "../../api/client";
import PersonOpenLoops from "./PersonOpenLoops.svelte";

function loop(id = 42, kind = "reply_owed", summary = "Review the draft?") {
  return {
    kind,
    anchor_message_id: id,
    conversation_id: id + 65,
    source_id: 1,
    channel: "email",
    counterparty: {
      participant_id: 3,
      display_name: "Alex",
      address: "a@x.test",
    },
    summary,
    owed_since_at: new Date(Date.now() - 2 * 86400_000).toISOString(),
    last_activity_at: new Date(Date.now() - 86400_000).toISOString(),
  };
}

function clientFor(
  items: ReturnType<typeof loop>[],
  truncated = false,
  skipped = 0,
  coverageIncomplete = false,
  behindSources: object[] = [],
  behindSourcesUnknown = false,
) {
  const fetcher = vi.fn<typeof fetch>(async () =>
    Response.json({
      items,
      truncated,
      skipped_unparseable: skipped,
      coverage_incomplete: coverageIncomplete,
      behind_sources: behindSources,
      behind_sources_unknown: behindSourcesUnknown,
    }),
  );
  return { client: createAPIClient(fetcher), fetcher };
}

describe("PersonOpenLoops", () => {
  it("lists a person's loops with reader links", async () => {
    const { client, fetcher } = clientFor([
      loop(42),
      loop(43, "awaiting_reply", ""),
    ]);
    render(PersonOpenLoops, { client, personID: 7 });
    expect(screen.getByRole("heading", { name: "Open loops" })).toBeDefined();
    expect(screen.getByRole("status").textContent).toContain("Loading");
    const link = await screen.findByRole("link", { name: "Review the draft?" });
    expect(link.getAttribute("href")).toBe("/messages/42");
    expect(
      screen.getByRole("link", { name: "(no subject)" }).getAttribute("href"),
    ).toBe("/messages/43");
    expect(screen.getByText("Waiting on you")).toBeDefined();
    expect(screen.getByText("Waiting on them")).toBeDefined();
    expect(screen.getAllByText("2d")).toHaveLength(2);
    expect(screen.getByText("2 open")).toBeDefined();
    expect(screen.queryByText(/could not be read/)).toBeNull();
    expect(screen.queryByText(/may be missing/)).toBeNull();
    const request = fetcher.mock.calls[0]?.[0];
    const url = new URL(
      request instanceof Request ? request.url : String(request),
      "http://localhost",
    );
    expect(url.pathname).toBe("/api/v1/loops");
    expect(url.searchParams.get("person_id")).toBe("7");
    expect(url.searchParams.get("limit")).toBe("200");
    expect(screen.queryByRole("button", { name: "Show more" })).toBeNull();
  });

  it("shows the five oldest loops until expanded and resets for another person", async () => {
    const { client } = clientFor([
      ...Array.from({ length: 6 }, (_, i) => ({
        ...loop(i + 1, "awaiting_reply", `Question ${i + 1}`),
        owed_since_at: new Date(Date.now() - (9 - i) * 86400_000).toISOString(),
      })),
      loop(7, "reply_owed", "Can you call me?"),
    ]);
    const view = render(PersonOpenLoops, { client, personID: 7 });

    expect(await screen.findByText("7 open")).toBeDefined();
    expect(screen.getByText("Waiting on them")).toBeDefined();
    expect(screen.getAllByRole("link").map((link) => link.textContent)).toEqual([
      "Question 1", "Question 2", "Question 3", "Question 4", "Question 5",
    ]);
    expect(screen.queryByText("Waiting on you")).toBeNull();

    screen.getByRole("button", { name: "Show more" }).click();
    expect(await screen.findByRole("link", { name: "Can you call me?" })).toBeDefined();
    expect(screen.getByText("Waiting on you")).toBeDefined();
    expect(screen.getAllByRole("link")).toHaveLength(7);
    expect(screen.queryByRole("button", { name: "Show more" })).toBeNull();

    await view.rerender({ client, personID: 8 });
    expect(await screen.findByRole("button", { name: "Show more" })).toBeDefined();
    expect(screen.getAllByRole("link")).toHaveLength(5);
  });

  it("keeps 200 loops visible while retrying the next page", async () => {
    const items = Array.from({ length: 200 }, (_, i) => loop(i + 1));
    const cursor = "2026-01-01T00:00:00Z,200";
    const fetcher = vi.fn<typeof fetch>()
      .mockResolvedValueOnce(Response.json({ items, truncated: true, next_cursor: cursor }))
      .mockRejectedValueOnce(new Error("temporary failure"))
      .mockResolvedValueOnce(Response.json({ items: [loop(201, "reply_owed", "Can you call me?")] }));
    render(PersonOpenLoops, { client: createAPIClient(fetcher), personID: 7 });

    const more = await screen.findByRole("button", { name: "Show more" });
    more.click();
    await tick();
    expect(screen.getByText("200+ open")).toBeDefined();
    expect(fetcher).toHaveBeenCalledTimes(1);
    more.click();
    expect((await screen.findByRole("alert")).textContent).toContain("Couldn't load more");
    expect(screen.getAllByRole("link")).toHaveLength(200);
    more.click();
    expect(await screen.findByText("201 open")).toBeDefined();
    expect(screen.getByText("Can you call me?")).toBeDefined();
    expect(screen.queryByRole("alert")).toBeNull();
    expect(screen.queryByRole("button", { name: "Show more" })).toBeNull();
    for (const [request] of fetcher.mock.calls.slice(1)) {
      const url = new URL(request instanceof Request ? request.url : String(request), "http://localhost");
      expect(url.searchParams.get("person_id")).toBe("7");
      expect(url.searchParams.get("cursor")).toBe(cursor);
    }
  });

  it("keeps the expanded second page when checking more history", async () => {
    const items = Array.from({ length: 200 }, (_, i) => loop(i + 1));
    const last = loop(201, "reply_owed", "Can you call me?");
    const first = { items, truncated: true, next_cursor: "page-two" };
    const fetcher = vi.fn<typeof fetch>()
      .mockResolvedValueOnce(Response.json({ ...first, coverage_incomplete: true }))
      .mockResolvedValueOnce(Response.json({ items: [last] }))
      .mockResolvedValueOnce(Response.json(first))
      .mockRejectedValueOnce(new Error("temporary failure"))
      .mockResolvedValueOnce(Response.json({ ...first, next_cursor: "refreshed" }))
      .mockResolvedValueOnce(Response.json({ items: [last, loop(202)] }));
    render(PersonOpenLoops, { client: createAPIClient(fetcher), personID: 7 });

    const more = await screen.findByRole("button", { name: "Show more" });
    more.click();
    await tick();
    more.click();
    expect(await screen.findByText("201 open")).toBeDefined();
    screen.getByRole("button", { name: "Check more" }).click();
    expect((await screen.findByRole("alert")).textContent).toContain("Couldn't check more");
    expect(screen.getByText("201 open")).toBeDefined();
    expect(screen.getByText("Can you call me?")).toBeDefined();
    screen.getByRole("button", { name: "Check more" }).click();
    await screen.findByText("202 open");
    expect(screen.getByText("Can you call me?")).toBeDefined();
    expect(screen.queryByRole("button", { name: "Check more" })).toBeNull();
    const request = fetcher.mock.calls.at(-1)![0];
    const url = new URL(request instanceof Request ? request.url : String(request), "http://localhost");
    expect(url.searchParams.get("cursor")).toBe("refreshed");
  });

  it("shows a plus when more loops are open than the card lists", async () => {
    const { client } = clientFor(
      [loop(1), loop(2), loop(3), loop(4), loop(5)],
      true,
    );
    render(PersonOpenLoops, { client, personID: 7 });
    expect(await screen.findByText("5+ open")).toBeDefined();
  });

  it("says how many messages could not be read, with or without loops", async () => {
    const populated = clientFor([loop(1)], false, 2);
    const view = render(PersonOpenLoops, { client: populated.client, personID: 7 });
    expect(await screen.findByRole("link", { name: "Review the draft?" })).toBeDefined();
    expect(
      screen.getByText(
        "2 messages could not be read, so a reply in one may have settled a loop.",
      ),
    ).toBeDefined();
    view.unmount();

    const empty = clientFor([], false, 1);
    render(PersonOpenLoops, { client: empty.client, personID: 7 });
    expect(
      await screen.findByText("Nothing open with this person."),
    ).toBeDefined();
    expect(
      screen.getByText(
        "1 message could not be read, so a reply in it may have settled a loop.",
      ),
    ).toBeDefined();
    expect(screen.queryByText(/open$/)).toBeNull();
  });

  it("names the accounts that are behind, with or without loops", async () => {
    const behind = [
      {
        source_id: 4,
        source_type: "gmail",
        identifier: "me@example.com",
        last_synced_at: new Date(Date.now() - 3 * 86400_000).toISOString(),
        hint: "Run 'msgvault sync --source-id 4'.",
      },
      {
        source_id: 5,
        source_type: "slack",
        identifier: "T0EXAMPLE",
        display_name: "Work",
        hint: "Check msgvault's Sources page.",
      },
      {
        source_id: 6,
        source_type: "imap",
        identifier: "imaps://team%40example.com@imap.example.com:993",
        display_name: "team@example.com",
        hint: "Run 'msgvault sync-full --source-id 6'.",
      },
      // Accounts that are not in the archive yet have no source_id.
      {
        source_type: "apple_messages",
        identifier: "apple-messages",
        hint: "Its scheduled sync failed: permission denied",
      },
      {
        source_type: "whatsapp",
        identifier: "+12025550105",
        hint: "Its scheduled sync hasn't saved anything yet.",
      },
    ];
    for (const items of [[loop()], []]) {
      const { client } = clientFor(items, false, 0, false, behind);
      const view = render(PersonOpenLoops, { client, personID: 7 });
      expect(
        await screen.findByText("Newer messages may be missing from:"),
      ).toBeDefined();
      expect(
        screen.getByText("me@example.com · Gmail · last synced 3 days ago"),
      ).toBeDefined();
      expect(screen.getByText("Run 'msgvault sync --source-id 4'.")).toBeDefined();
      expect(screen.getByText("Work · Slack · T0EXAMPLE · never synced")).toBeDefined();
      expect(screen.getByText("Check msgvault's Sources page.")).toBeDefined();
      expect(screen.getByText("team@example.com · IMAP · never synced")).toBeDefined();
      expect(screen.getByText("Its scheduled sync failed: permission denied")).toBeDefined();
      expect(screen.getByText("+12025550105 · WhatsApp · never synced")).toBeDefined();
      view.unmount();
    }
  });

  it("says when it could not check which accounts are behind", async () => {
    const { client } = clientFor([loop()], false, 0, false, [], true);
    render(PersonOpenLoops, { client, personID: 7 });
    expect(
      await screen.findByText(
        "Couldn't read when accounts last synced, so newer messages may be missing.",
      ),
    ).toBeDefined();
  });

  it("warns when the scan could not cover all stored originals", async () => {
    const { client } = clientFor([loop()], false, 0, true);
    const view = render(PersonOpenLoops, { client, personID: 7 });
    expect(await screen.findByRole("button", { name: "Check more" })).toBeDefined();
    view.unmount();

    const empty = clientFor([], false, 0, true);
    render(PersonOpenLoops, { client: empty.client, personID: 7 });
    expect(await screen.findByText("No open loops found. Some messages haven't been checked yet."))
      .toBeDefined();
  });

  it("checks more archive history when coverage is incomplete", async () => {
    const fetcher = vi.fn<typeof fetch>()
      .mockResolvedValueOnce(Response.json({
        items: [loop()],
        truncated: false,
        skipped_unparseable: 0,
        coverage_incomplete: true,
      }))
      .mockRejectedValueOnce(new Error("temporary failure"))
      .mockResolvedValueOnce(Response.json({
        items: [loop(), loop(43, "awaiting_reply", "Can you review this?")],
        truncated: false,
        skipped_unparseable: 0,
        coverage_incomplete: false,
      }));
    render(PersonOpenLoops, { client: createAPIClient(fetcher), personID: 7 });

    const button = await screen.findByRole("button", { name: "Check more" });
    expect(fetcher).toHaveBeenCalledTimes(1);
    button.click();

    expect((await screen.findByRole("alert")).textContent).toContain(
      "Couldn't check more archive history.",
    );
    expect(screen.getByRole("link", { name: "Review the draft?" })).toBeDefined();
    expect(screen.getByRole("button", { name: "Check more" })).toBeDefined();
    button.click();

    expect(await screen.findByRole("link", { name: "Can you review this?" }))
      .toBeDefined();
    expect(fetcher).toHaveBeenCalledTimes(3);
    expect(screen.queryByRole("button", { name: "Check more" })).toBeNull();
  });

  it("shows an error", async () => {
    const client = createAPIClient(
      vi.fn<typeof fetch>(async () =>
        Response.json(
          { error: "internal_error", message: "boom" },
          { status: 500 },
        ),
      ),
    );
    render(PersonOpenLoops, { client, personID: 7 });
    expect((await screen.findByRole("alert")).textContent).toContain(
      "Couldn't load open loops.",
    );
  });

  it.each(["initial", "next"])("ignores a late %s page after selection changes", async (page) => {
    let resolveOld!: (response: Response | PromiseLike<Response>) => void;
    const old = new Promise<Response>((resolve) => {
      resolveOld = resolve;
    });
    const client = createAPIClient(
      vi.fn<typeof fetch>(async (input) => {
        const request = input instanceof Request ? input : new Request(input);
        const params = new URL(request.url).searchParams;
        if (params.get("person_id") === "7") {
          if (page === "initial" || params.has("cursor")) return old;
          return Response.json({
            items: Array.from({ length: 6 }, (_, i) => loop(i + 1)),
            truncated: true,
            next_cursor: "next",
          });
        }
        return Response.json({
          items: [],
          truncated: false,
          skipped_unparseable: 0,
          coverage_incomplete: false,
        });
      }),
    );
    const view = render(PersonOpenLoops, { client, personID: 7 });
    if (page === "next") {
      const more = await screen.findByRole("button", { name: "Show more" });
      more.click();
      await tick();
      more.click();
      await screen.findByRole("button", { name: "Loading…" });
    }
    await view.rerender({ client, personID: 8 });
    expect(
      await screen.findByText("Nothing open with this person."),
    ).toBeDefined();
    const response = Response.json({
      items: [loop()],
      truncated: false,
      skipped_unparseable: 0,
      coverage_incomplete: false,
    });
    const readText = response.text.bind(response);
    const consumed = new Promise<void>((resolve) => {
      vi.spyOn(response, "text").mockImplementation(() => {
        const reading = readText();
        void reading.then(() => resolve());
        return reading;
      });
    });
    resolveOld(response);
    await consumed;
    await tick();
    expect(screen.queryByText("Review the draft?")).toBeNull();
  });
});
