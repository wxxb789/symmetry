defmodule SymmetryControl.Archive.WireTest do
  use SymmetryControl.DataCase

  alias SymmetryControl.Archive.Ingest
  alias SymmetryControl.Archive.Wire
  alias SymmetryControl.Fixtures.Archive

  @instance %{id: "0b0b0b0b-0000-4000-8000-000000000000"}
  @limit 2 * 1024 * 1024

  defp encoded(turns, overrides \\ %{}) do
    @instance
    |> Archive.body("acme/widgets", [%{"turns" => turns}])
    |> Map.merge(overrides)
    |> Jason.encode!()
  end

  defp code(body) do
    case Wire.decode_ingest(body, nil) do
      {:ok, _} -> :ok
      {:error, failure} -> failure.code
    end
  end

  test "batch content rules are enforced on the decoded request" do
    turns = fn n -> Enum.map(1..n, &Archive.turn(&1, "t")) end

    sessions =
      Enum.map([51, 50], fn n -> Archive.session("acme/widgets", %{"turns" => turns.(n)}) end)

    tampered = Archive.turn(1, "real", %{"content_text" => "forged"})

    assert code(encoded(turns.(100))) == :ok
    assert code(encoded([], %{"sessions" => sessions})) == "too_many_turns"
    assert code(encoded([tampered])) == "content_sha256_mismatch"

    assert 1 |> turns.() |> encoded() |> Jason.decode!() |> Map.delete("batch_id") |> Jason.encode!() |> code() ==
             "malformed_wire_json"

    assert Ingest.ingest(nil, %{"instance_id" => @instance.id, "sessions" => []}) ==
             {:error, :batch_id_required}
  end

  describe "gzip" do
    test "a body spanning many input chunks decodes completely" do
      payload = 200_000 |> :crypto.strong_rand_bytes() |> Base.encode64()
      compressed = :zlib.gzip(payload)
      assert byte_size(compressed) > 8 * 4096
      assert Wire.decompress(compressed, "gzip") == {:ok, payload}
    end

    test "truncated input is invalid and output over 2 MiB is refused" do
      compressed = :zlib.gzip(:binary.copy("a", 100_000))
      truncated = binary_part(compressed, 0, byte_size(compressed) - 12)
      assert {:error, %{code: "invalid_gzip"}} = Wire.decompress(truncated, "gzip")

      assert {:ok, _} = Wire.decompress(:zlib.gzip(:binary.copy("a", @limit)), "gzip")

      assert {:error, %{status: :request_entity_too_large, code: "decompressed_body_too_large"}} =
               Wire.decompress(:zlib.gzip(:binary.copy("a", @limit + 1)), "gzip")
    end
  end

  # `jsonb::text` adds separator spaces and expands exponents; the cap is measured that way.
  describe "structured_payload cap" do
    @cap 16_384
    @lexemes [1.0e3, 1.0e-3, 1.0e-20, -2.5e-7, 1.5e22, -0.0, 12.5, 7, true, nil, "é\n\"", []]

    # A payload whose jsonb text is exactly `bytes` long around `value`.
    defp payload(value, bytes) do
      %{rows: [[base]]} =
        Repo.query!("SELECT octet_length(($1::text)::jsonb::text)", [
          Jason.encode!(%{"v" => value, "pad" => ""})
        ])

      %{"v" => value, "pad" => String.duplicate("x", bytes - base)}
    end

    test "16,384 PostgreSQL jsonb bytes are accepted and one more is refused" do
      for value <- @lexemes, {bytes, expected} <- [{@cap, :ok}, {@cap + 1, "structured_payload_too_large"}] do
        turn = Archive.turn(1, "t", %{"structured_payload" => payload(value, bytes)})
        assert code(encoded([turn])) == expected, "#{inspect(value)} at #{bytes}"
      end
    end
  end
end
