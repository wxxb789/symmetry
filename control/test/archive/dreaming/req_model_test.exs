defmodule SymmetryControl.Archive.Dreaming.ReqModelTest do
  # async: false because the Dream config is application env.
  use ExUnit.Case, async: false

  alias SymmetryControl.Archive.Dreaming.ReqModel
  alias SymmetryControl.TestEnv

  @payload %{"turns" => [], "max_cost_microusd" => 1_000_000, "max_output_tokens" => 100}

  defp configure(respond, overrides \\ []) do
    test = self()

    plug = fn conn ->
      {:ok, body, conn} = Plug.Conn.read_body(conn)
      send(test, {:sent, Jason.decode!(body), byte_size(body)})
      respond.(conn)
    end

    config = [
      model_url: "http://model.invalid/v1",
      model_name: "m",
      worst_case_input_microusd_per_token: 2,
      worst_case_output_microusd_per_token: 3,
      req_plug: plug
    ]

    TestEnv.put_env(:dreaming, Keyword.merge(config, overrides))
  end

  defp reply(body, status \\ 200),
    do: fn conn -> Plug.Conn.send_resp(conn, status, if(is_binary(body), do: body, else: Jason.encode!(body))) end

  test "over-budget or unpriced requests are refused without sending a byte" do
    cases = [
      {[max_input_bytes: 10], @payload, :input_budget_exceeded},
      {[], %{@payload | "max_cost_microusd" => 10}, :cost_limit_exceeded},
      {[model_pricing: %{}], @payload, :unknown_model_pricing}
    ]

    for {overrides, payload, reason} <- cases do
      configure(reply(%{"notes" => []}), overrides)
      assert ReqModel.propose(payload) == {:error, {:spend, 0, reason}}
      refute_received {:sent, _, _}
    end
  end

  test "output token caps are sent and verified usage settles the spend" do
    usage = %{"prompt_tokens" => 10, "completion_tokens" => 4}
    configure(reply(%{"notes" => [], "usage" => usage, "actual_spend_microusd" => 1}))

    assert {:ok, %{"actual_spend_microusd" => 32, "usage_verified" => true}} =
             ReqModel.propose(@payload)

    assert_received {:sent, %{"max_tokens" => 100, "max_completion_tokens" => 100, "model" => "m"}, _}
  end

  test "spend without verified usage is at least the worst case" do
    for reported <- [%{}, %{"actual_spend_microusd" => 1}] do
      configure(reply(Map.merge(%{"notes" => []}, reported)))
      assert {:ok, result} = ReqModel.propose(@payload)
      assert_received {:sent, _, bytes}
      assert result["usage_verified"] == false
      assert result["actual_spend_microusd"] == bytes * 2 + 100 * 3
    end
  end

  test "an oversized response of any status is cut off and books the full ceiling" do
    for status <- [200, 500] do
      configure(reply(String.duplicate("x", 2_000), status), max_response_bytes: 1_000)
      assert ReqModel.propose(@payload) == {:error, {:spend, 1_000_000, :response_too_large}}
    end
  end
end
