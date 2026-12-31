defmodule SymmetryControlWeb.WireErrorsTest do
  use ExUnit.Case, async: true

  alias SymmetryControl.Contracts
  alias SymmetryControlWeb.WireErrors

  test "a catalogued atom maps to its code, status and retry disposition over HTTP and channels" do
    for {reason, status, code} <- [
          {:run_not_found, 404, "run_not_found"},
          {:driver_revision_mismatch, 409, "driver_revision_mismatch"},
          {:invalid_status, 422, "invalid_request"},
          {{:chunk_seq_gap, 3}, 409, "chunk_seq_gap"}
        ] do
      conn = WireErrors.error(Plug.Test.conn(:get, "/"), reason, detail: "why")
      body = Jason.decode!(conn.resp_body)

      assert conn.halted
      assert {conn.status, body["error"]} == {status, code}
      assert :ok = Contracts.validate("wire-error", body)

      assert {:error, %{error: ^code, retry: retry}} = WireErrors.channel_error(reason)
      assert retry == body["retry"]
    end
  end

  test "an uncatalogued atom raises instead of reaching the wire" do
    for reason <- [:definitely_not_catalogued, :protocol_retired] do
      refute WireErrors.catalogued?(reason)

      assert_raise WireErrors.UncataloguedError, fn -> WireErrors.error(Plug.Test.conn(:get, "/"), reason) end
      assert_raise WireErrors.UncataloguedError, fn -> WireErrors.channel_error(reason) end
      assert_raise WireErrors.UncataloguedError, fn -> WireErrors.code!(reason) end
    end
  end
end
