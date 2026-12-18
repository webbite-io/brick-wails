import { describe, expect, it } from "vitest";
import { activityPresentation } from "./activity";

describe("activity", () => {
  it("labels file and folder events as before", () => {
    expect(activityPresentation({ kind: "upload", relPath: "a.txt" })).toEqual({ icon: "up", text: "Uploaded a.txt" });
    expect(activityPresentation({ kind: "move", relPath: "b.txt" })).toEqual({ icon: "move", text: "b.txt" });
    expect(activityPresentation({ kind: "keep-both", relPath: "c.txt" })).toEqual({ icon: "copy", text: "Kept both copies of c.txt" });
  });

  it("names package events with the kind's noun", () => {
    expect(activityPresentation({ kind: "move-package", relPath: "Report.wdoc", noun: "document" }).text).toBe("Moved document Report.wdoc");
    expect(activityPresentation({ kind: "trash-package", relPath: "Report.wdoc", noun: "document" }).text).toBe("Removed document Report.wdoc");
    expect(activityPresentation({ kind: "reject-pointer", relPath: "X.wdoc", noun: "document" })).toEqual({ icon: "warning", text: "Not a document in this account: X.wdoc" });
  });

  it("falls back to generic words for a kind without a noun", () => {
    expect(activityPresentation({ kind: "add-package", relPath: "Budget.webbite" }).text).toBe("Added item Budget.webbite");
  });

  it("shows just the path for a kind it doesn't know", () => {
    expect(activityPresentation({ kind: "something-new", relPath: "x" })).toEqual({ icon: null, text: "x" });
  });
});
