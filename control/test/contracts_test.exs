defmodule SymmetryControl.ContractsTest do
  use SymmetryControl.DataCase, async: false

  alias SymmetryControl.Contracts
  alias SymmetryControl.Contracts.RawJson
  alias SymmetryControl.Settings
  alias SymmetryControlWeb.Plugs.ProtocolVersion

  test "raw scanner accepts bounded valid documents" do
    assert :ok = RawJson.scan(~s({"a":1,"b":[true,null,"x"],"c":{"d":-2}}))
    assert :ok = RawJson.scan(~s({"max":9007199254740991,"min":-9007199254740991}))
    assert :ok = RawJson.scan(~s({"escaped":"\\u00e9","emoji":"\\ud83d\\ude00"}))
    assert :ok = RawJson.scan(" \n\t" <> ~s({"a":1}) <> "\r\n ")
  end

  test "raw scanner rejects duplicate members at any depth" do
    assert {:error, {:duplicate_key, _}} = RawJson.scan(~s({"a":1,"a":2}))
    assert {:error, {:duplicate_key, _}} = RawJson.scan(~s({"outer":{"b":1,"b":2}}))
  end

  test "raw scanner rejects invalid UTF-8 bytes" do
    assert {:error, {:invalid_utf8, _}} = RawJson.scan(~s({"a":") <> <<0xFF>> <> ~s("}))
    assert {:error, {:invalid_utf8, _}} = RawJson.scan(~s({"a":"\\ud800"}))
  end

  test "raw scanner rejects unsafe bare integers" do
    assert {:error, {:unsafe_integer, _}} = RawJson.scan(~s({"n":9007199254740992}))
    assert {:error, {:unsafe_integer, _}} = RawJson.scan(~s({"n":-9007199254740992}))
  end

  test "raw scanner rejects malformed and trailing documents" do
    assert {:error, {:invalid_json, _}} = RawJson.scan(~s({"a":}))
    assert {:error, {:invalid_json, _}} = RawJson.scan(~s({"a":"unterminated}))
    assert {:error, {:invalid_json, _}} = RawJson.scan("  \n{")
    assert {:error, {:trailing_data, _}} = RawJson.scan(~s({"a":1}garbage))
    assert {:error, {:trailing_data, _}} = RawJson.scan(~s({"a":1}{"b":2}))
  end

  test "raw scanner bounds numbers, escapes, nesting, and input size" do
    assert :ok = RawJson.scan(~s({"max":1.7976931348623157e308,"underflow":1e-400}))
    assert {:error, {:invalid_json, _}} = RawJson.scan(~s({"n":1e400}))
    assert {:error, {:invalid_json, _}} = RawJson.scan(~s({"n":-1e309}))
    assert {:error, {:invalid_json, _}} = RawJson.scan(~s({"a":") <> "\\u€" <> ~s("}))
    assert {:error, {:invalid_json, _}} = RawJson.scan(String.duplicate("[", 300) <> String.duplicate("]", 300))
    assert {:error, {:payload_too_large, _}} = RawJson.scan(String.duplicate(" ", 1_048_577))
  end

  test "shared fixture corpus agrees across the Elixir boundary" do
    assert :ok = Contracts.verify_corpus(Settings.contracts_dir())
  end

  test "every generated schema declares JSON Schema Draft 2020-12" do
    directory = Path.join([Settings.contracts_dir(), "generated", "schemas"])

    schemas =
      directory
      |> Path.join("*.schema.json")
      |> Path.wildcard()

    assert length(schemas) >= 47

    for file <- schemas do
      assert %{"$schema" => "https://json-schema.org/draft/2020-12/schema"} =
               file |> File.read!() |> Jason.decode!()
    end
  end

  test "decode applies the raw scan before schema validation" do
    valid =
      File.read!(Path.join([Settings.contracts_dir(), "fixtures", "schema", "room-event", "valid", "basic.json"]))

    assert {:ok, %{"schema_version" => "symmetry.v2.room_event"}} = Contracts.decode(:room_event, valid)

    assert {:error, :duplicate_key, _} =
             Contracts.decode(:room_event, ~s({"schema_version":"symmetry.v2.room_event","seq":1,"seq":2}))

    invalid =
      File.read!(
        Path.join([
          Settings.contracts_dir(),
          "fixtures",
          "schema",
          "room-event",
          "invalid",
          "version-mismatch.json"
        ])
      )

    assert {:error, :schema_invalid, _} = Contracts.decode(:room_event, invalid)
  end

  test "jsv counts Unicode code points for minLength and maxLength" do
    two = JSV.build!(%{"type" => "string", "minLength" => 2, "maxLength" => 2}, warnings: :silence)

    # "e" + U+0301 is two code points but one grapheme cluster; Draft 2020-12 counts code points.
    assert {:ok, _} = JSV.validate("e\u0301", two, cast: false)
    assert {:error, %JSV.ValidationError{}} = JSV.validate("\u{1F600}", two, cast: false)

    one = JSV.build!(%{"type" => "string", "maxLength" => 1}, warnings: :silence)
    assert {:ok, _} = JSV.validate("\u{1F600}", one, cast: false)
  end

  test "shared Unicode boundary fixtures classify with code-point semantics" do
    directory = Path.join([Settings.contracts_dir(), "fixtures", "schema"])

    fixtures = [
      {"auth-session", "valid", "combining-mark-limit.json", :ok},
      {"auth-session", "valid", "astral-unicode-limit.json", :ok},
      {"receipts", "invalid", "loss-combining-overflow.json", :schema_invalid}
    ]

    for {schema, bucket, name, expected} <- fixtures do
      body = File.read!(Path.join([directory, schema, bucket, name]))
      result = Contracts.decode(schema, body)

      case {expected, result} do
        {:ok, {:ok, _data}} -> :ok
        {:schema_invalid, {:error, :schema_invalid, _}} -> :ok
        _other -> flunk("#{schema}/#{bucket}/#{name}: expected #{expected}, got #{inspect(result)}")
      end
    end

    # The decisive fixture: 130 code points (65 grapheme clusters) against maxLength 128.
    body = File.read!(Path.join([directory, "receipts", "invalid", "loss-combining-overflow.json"]))
    assert :ok = RawJson.scan(body)
    decoded = Jason.decode!(body)
    assert length(String.to_charlist(hd(decoded["fidelity"]["losses"]))) == 130
  end

  test "protocol_version is the generated contract version and mismatches are rejected" do
    assert Contracts.protocol_version() == "2.2.0"

    conn =
      :get
      |> Plug.Test.conn("/api/v2/healthz")
      |> Plug.Conn.put_req_header("x-symmetry-protocol-version", Contracts.protocol_version())
      |> ProtocolVersion.call([])

    refute conn.halted

    rejected =
      :get
      |> Plug.Test.conn("/api/v2/healthz")
      |> Plug.Conn.put_req_header("x-symmetry-protocol-version", "2.1.0")
      |> ProtocolVersion.call([])

    assert rejected.halted
    assert rejected.status == 422
    body = Jason.decode!(rejected.resp_body)
    assert body["error"] == "protocol_version_mismatch"
    assert body["retry"] == "never"
    assert {:ok, ^body} = Contracts.decode(:wire_error, rejected.resp_body)

    absent =
      :get
      |> Plug.Test.conn("/api/v2/healthz")
      |> ProtocolVersion.call([])

    refute absent.halted
  end
end
