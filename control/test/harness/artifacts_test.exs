defmodule SymmetryControl.HarnessArtifactsTest do
  use ExUnit.Case, async: true

  alias SymmetryControl.HarnessArtifacts

  defp shared_cases(area) do
    [SymmetryControl.Contracts.contracts_root(), "fixtures", area, "cases.json"]
    |> Path.join()
    |> File.read!()
    |> Jason.decode!()
    |> Map.fetch!("cases")
  end

  # The daemon runs the same fixtures; disagreement would let executable content
  # through without the explicit acknowledgement. They include the YAML-in-config
  # bypasses (lone CR, NEL, U+2028/2029, escaped duplicate JSON keys).
  test "executable classification matches the shared fixtures" do
    cases = shared_cases("executable")
    names = MapSet.new(cases, & &1["name"])

    for required <- ~w(executable-bit-file stdio-mcp-server remote-only-mcp-server plain-markdown-skill
          omp-settings-json-with-yaml-extensions-as-rule omp-settings-json-yaml-lone-cr-extensions-fails-closed
          omp-settings-json-yaml-unicode-ps-extensions-fails-closed
          omp-settings-json-escaped-duplicate-json-key-fails-closed) do
      assert required in names
    end

    for %{"name" => name, "artifact" => artifact, "expected_executable" => expected} <- cases do
      assert {:ok, canonical} = HarnessArtifacts.canonicalize([artifact])
      assert HarnessArtifacts.executable?(canonical) == expected, name
    end
  end

  test "proposal preview digests match the shared fixtures" do
    for %{"name" => name, "fields" => fields, "preview_sha256" => expected} <- shared_cases("preview") do
      values =
        Enum.map(
          ~w(artifact_id target_path content_sha256 base_content_sha256 unified_diff managed_patch),
          &fields[&1]
        )

      assert HarnessArtifacts.proposal_preview_sha256(values) == expected, name
    end
  end

  # Golden vectors from an independent implementation of the published v2 framing.
  @skill_digest "49a8f43aa36afa763fada1112177bf160576fb17ddad5b66530b6f0fba7a0cb9"
  @rule_digest "f79faf0149125aa1e31bd768324b87b10c0bdf385f9f1f09a693c63da3c1b356"
  @manifest_digest "d1d1e81dd98703edabf668770eac896e1729d0b16ef49aa8af12e34658f7bb8f"
  @binary <<0x89, 0x50, 0x4E, 0x47, 0xFF, 0xFE>>

  defp file(path, mode, content), do: %{"path" => path, "mode" => mode, "content_base64" => Base.encode64(content)}

  defp skill do
    %{
      "id" => "skill-review",
      "kind" => "skill",
      "scope" => "team",
      "target_path" => "~/.agents/skills/team--review",
      "transport" => "Skill_Directory",
      "mixed_config" => false,
      "managed_keys" => ["b", "a"],
      "credential_references" => %{"Z" => "z-ref", "A" => "a-ref"},
      "files" => [
        file("run.sh", 0o755, "#!/bin/sh\n"),
        file("SKILL.md", 0, "# Review\n"),
        file("logo.bin", 0o644, @binary)
      ]
    }
  end

  defp rule do
    %{
      "id" => "rule-a",
      "kind" => "rule",
      "scope" => "team",
      "target_path" => "~/.codex/AGENTS.md",
      "transport" => "file",
      "mixed_config" => true,
      "files" => [file("AGENTS.md", 0o644, "be kind\n")]
    }
  end

  test "artifact and manifest digests follow the v2 framing, independent of submission order" do
    for artifacts <- [[skill(), rule()], [rule(), Map.update!(skill(), "files", &Enum.reverse/1)]] do
      assert {:ok, canonical} = HarnessArtifacts.canonicalize(artifacts)
      digests = Map.new(canonical, &{&1["id"], &1["content_sha256"]})

      assert digests == %{"skill-review" => @skill_digest, "rule-a" => @rule_digest}
      assert HarnessArtifacts.verify_manifest(canonical, String.upcase(@manifest_digest)) == :ok

      assert HarnessArtifacts.verify_manifest(canonical, String.duplicate("0", 64)) ==
               {:error, :manifest_digest_mismatch}
    end

    assert HarnessArtifacts.canonicalize([Map.put(skill(), "content_sha256", @rule_digest)]) ==
             {:error, :artifact_digest_mismatch}
  end

  test "mode 0 becomes 0644 and binary content is bound as bytes but stored only as base64" do
    assert {:ok, [canonical]} = HarnessArtifacts.canonicalize([skill()])
    by_path = fn artifact -> Map.new(artifact["files"], &{&1["path"], &1}) end

    assert by_path.(canonical)["SKILL.md"]["mode"] == 0o644
    assert by_path.(canonical)["logo.bin"]["content"] == @binary

    assert [wire] = HarnessArtifacts.wire([canonical])
    stored = by_path.(wire)["logo.bin"]
    refute Map.has_key?(stored, "content")
    assert Base.decode64!(stored["content_base64"]) == @binary
    assert {:ok, _} = Jason.encode(wire)
  end
end
