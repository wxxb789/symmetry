defmodule SymmetryControl.PrReview.PacketTest do
  # async: false - provider config and the Req plug are application env.
  use SymmetryControl.DataCase, async: false

  import SymmetryControl.PrReviewWorld

  alias SymmetryControl.PrReview.Packet

  setup do
    configure(exportable_to_pr_review: ["docs/design/README.md"])
    %{github: new()}
  end

  defp entry(path, status \\ "modified", previous \\ nil) do
    base = %{"filename" => path, "status" => status}
    if previous, do: Map.put(base, "previous_filename", previous), else: base
  end

  test "diff, blobs and fetches exclude private paths, renames out of them and unlisted docs", ctx do
    excluded = [
      {".mcp.json", nil},
      {"hooks/pre-commit", nil},
      {".git/config", nil},
      {".env.local", nil},
      {"src/renamed.ts", ".env"},
      {"docs/internal.md", nil},
      {"notes.txt", "docs/internal.md"}
    ]

    diff =
      Enum.map_join([{"src/a.ts", nil}, {"docs/design/README.md", nil} | excluded], fn {path, previous} ->
        "diff --git a/#{previous || path} b/#{path}\n+marker #{previous} #{path}\n"
      end)

    files =
      Enum.map([{"src/a.ts", nil}, {"docs/design/README.md", nil} | excluded], fn {p, prev} ->
        entry(p, "modified", prev)
      end)

    serve!(github: github(files: files, diff: diff))

    assert {:ok, packet} = ctx.github |> request!() |> Packet.build()

    assert [%{"path" => "src/a.ts"}] = packet["files"]
    assert [%{"path" => "docs/design/README.md"}] = packet["docs"]
    assert Regex.scan(~r/^\+marker.*$/m, packet["diff"]) == [["+marker  src/a.ts"], ["+marker  docs/design/README.md"]]

    for {path, _previous} <- excluded do
      refute_received {:http, "github.test", "/repos/acme/widgets/contents/" <> ^path, _}
    end
  end

  test "drift of base or head between the metadata and follow-up calls fails the build", ctx do
    request = request!(ctx.github)

    for {key, error} <- [{"base", :base_changed}, {"head", :head_advanced}] do
      {:ok, calls} = Agent.start_link(fn -> 0 end)
      stable = github()
      drifted = github(meta: %{key => put_in(github_meta()[key]["sha"], String.duplicate("9", 40))})

      # The first metadata read matches; the re-check after the comparison does not.
      serve!(
        github: fn conn ->
          if conn.request_path =~ "/pulls/" and Agent.get_and_update(calls, &{&1, &1 + 1}) > 0,
            do: drifted.(conn),
            else: stable.(conn)
        end
      )

      assert Packet.build(request) == {:error, error}
    end
  end

  test "changed files are capped at 200 and the truncation is reported", ctx do
    request = request!(ctx.github)

    for {total, expected} <- [
          {201, %{"files_truncated" => true, "total_changed_files" => 201}},
          {300, %{"files_truncated" => true, "total_changed_files_unknown" => true}}
        ] do
      # Removed files have no head blob; only the two modified ones are included.
      files = [entry("src/a.ts"), entry("src/b.ts") | for(i <- 3..total, do: entry("src/#{i}.ts", "removed"))]
      serve!(github: github(files: files))

      assert {:ok, packet} = Packet.build(request)
      assert Map.take(packet, ["files_truncated", "total_changed_files", "total_changed_files_unknown"]) == expected
      assert {packet["scanned_files"], packet["included_files"]} == {200, 2}
    end
  end

  test "binary and oversized blobs are marked omitted, never /dev/null; raw bodies are accepted" do
    items = fn
      "/assets/logo.bin", _oid -> {"application/octet-stream", <<0, 1, 2>>}
      "/src/big.txt", _oid -> {"text/plain", String.duplicate("x", 65_537)}
      "/src/a.ts", oid -> {"text/plain", "raw #{binary_part(oid, 0, 1)}\n"}
    end

    changes = [change("edit", "/assets/logo.bin"), change("edit", "/src/big.txt"), change("edit", "/src/a.ts")]
    serve!(azure: azure(changes: changes, items: items))
    request = request!(new("azure_devops"))

    assert {:ok, packet} = Packet.build(request)
    assert packet["diff"] =~ "[binary/oversized blob omitted: binary]"
    assert packet["diff"] =~ "[binary/oversized blob omitted: oversized]"
    refute packet["diff"] =~ "/dev/null"
    assert [%{"path" => "src/a.ts", "content" => "raw 2\n"}] = packet["files"]

    serve!(azure: azure(changes: changes, items: fn _path, _oid -> 404 end))
    assert Packet.build(request) == {:error, {:upstream_status, 404}}
  end
end
