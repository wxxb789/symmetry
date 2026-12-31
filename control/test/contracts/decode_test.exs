defmodule SymmetryControl.Contracts.DecodeTest do
  use ExUnit.Case, async: true

  alias SymmetryControl.Contracts

  defp fixture(path), do: File.read!(Path.join([Contracts.contracts_root(), "fixtures", "schema", path]))

  test "the raw scan runs before schema validation" do
    assert {:ok, %{"schema_version" => "symmetry.v2.room_event"}} =
             Contracts.decode(:room_event, fixture("room-event/valid/basic.json"))

    # Also schema-invalid (no other members), yet reported as the raw defect.
    assert {:error, :duplicate_key, _} = Contracts.decode(:room_event, ~s({"seq":1,"seq":2}))

    assert {:error, :schema_invalid, _} =
             Contracts.decode(:room_event, fixture("room-event/invalid/version-mismatch.json"))
  end

  test "string lengths count Unicode code points, not graphemes, bytes or UTF-16 units" do
    receipts = Jason.decode!(fixture("receipts/valid/basic.json"))

    # fidelity.losses items have maxLength 128.
    for {loss, expected} <- [
          {String.duplicate("e\u0301", 64), :ok},
          {String.duplicate("e\u0301", 65), :error},
          {String.duplicate("\u{1F600}", 128), :ok},
          {String.duplicate("\u{1F600}", 129), :error}
        ] do
      body = put_in(receipts, ["fidelity", "losses"], [loss])
      result = Contracts.validate("receipts", body)
      assert expected == if(result == :ok, do: :ok, else: :error), "#{String.length(loss)} graphemes"
    end
  end
end
