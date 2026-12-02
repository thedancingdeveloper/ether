import { describe, expect, it } from "vitest";
import { schemaToFieldGroups } from "./types";

describe("plugin settings fields", () => {
  it.each([
    { fields: [{ key: "credential", type: "secret" }] },
    { properties: { credential: { kind: "secret" } } },
  ])("renders a schema-defined credential as a secret field", (schema) => {
    const groups = schemaToFieldGroups(schema, {}, {}, null);
    expect(groups[0]?.fields[0]).toMatchObject({ key: "credential", kind: "secret" });
  });
});
