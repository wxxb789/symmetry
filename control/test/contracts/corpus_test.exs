defmodule SymmetryControl.Contracts.CorpusTest do
  # The whole corpus and the schema dialect are gated once, by the `contracts` harness group
  # (cross-runtime parity and `schema-closure.test.ts`).
  use ExUnit.Case, async: true

  alias SymmetryControl.Contracts

  @tag :tmp_dir
  test "verify_corpus names each fixture whose verdict differs from the manifest", %{tmp_dir: dir} do
    File.mkdir_p!(Path.join(dir, "generated/schemas"))
    File.write!(Path.join(dir, "duplicate.json"), ~s({"a":1,"a":2}))

    for {declared, expected} <- [
          {"duplicate_key", :ok},
          {"ok", {:error, ["duplicate.json: expected ok, got duplicate_key"]}}
        ] do
      entry = %{"key" => "k", "kind" => "raw", "path" => "duplicate.json", "verdict" => declared}
      File.write!(Path.join(dir, "generated/corpus-manifest.json"), Jason.encode!([entry]))
      assert Contracts.verify_corpus(dir) == expected
    end
  end
end
