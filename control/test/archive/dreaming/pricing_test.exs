defmodule SymmetryControl.Archive.Dreaming.PricingTest do
  # async: false because it sets application and system env.
  use ExUnit.Case, async: false

  alias SymmetryControl.Archive.Dreaming.Pricing
  alias SymmetryControl.TestEnv

  @rates [worst_case_input_microusd_per_token: 7, worst_case_output_microusd_per_token: 11]

  test "the reservation covers the exact final payload, whose cost ceiling it states" do
    TestEnv.put_env(:dreaming, @rates)

    # Cost digits grow the payload, so a few of these sizes sit on a digit-width boundary.
    for padding <- 14_250..14_290 do
      prompt = %{"turns" => String.duplicate("x", padding), "max_cost_microusd" => 0}

      assert {:ok, {final, bytes, reserved}} = Pricing.resolve_fixed_point_prompt(prompt, 0, 10)
      assert bytes == byte_size(Jason.encode!(final))
      assert final["max_cost_microusd"] == reserved
      assert reserved == bytes * 7 + 10 * 11
    end

    assert {:ok, {_, _, 1_000_000}} = Pricing.resolve_fixed_point_prompt(%{}, 1_000_000, 10)
    assert Pricing.resolve_fixed_point_prompt(%{}, 0, 10, 1) == {:error, :cost_convergence_failed}
  end

  describe "runtime configuration" do
    @env ~w(SYMMETRY_DREAM_MODEL_URL SYMMETRY_DREAM_MODEL_API_KEY SYMMETRY_DREAM_MODEL_NAME
            SYMMETRY_DREAM_INPUT_MICROUSD_PER_1K SYMMETRY_DREAM_OUTPUT_MICROUSD_PER_1K
            SYMMETRY_DREAM_INPUT_MICROUSD_PER_TOKEN SYMMETRY_DREAM_OUTPUT_MICROUSD_PER_TOKEN
            SYMMETRY_DREAM_MODEL_PRICING_JSON)

    defp dreaming_config(env) do
      previous = Map.new(@env, &{&1, System.get_env(&1)})
      on_exit(fn -> Enum.each(previous, &restore/1) end)
      Enum.each(@env, &restore({&1, env[&1]}))

      "config/runtime.exs"
      |> Config.Reader.read!(env: :test)
      |> get_in([:symmetry_control, :dreaming])
    end

    defp restore({name, nil}), do: System.delete_env(name)
    defp restore({name, value}), do: System.put_env(name, value)

    test "per-1K rates and pricing JSON become per-token rates, rounded up" do
      rates =
        dreaming_config(%{
          "SYMMETRY_DREAM_INPUT_MICROUSD_PER_1K" => "3000",
          "SYMMETRY_DREAM_OUTPUT_MICROUSD_PER_1K" => "15001"
        })

      assert Pricing.resolve_rates(rates, "any", strict?: true) == {:ok, {3, 16}}

      json = ~s({"priced":{"input_microusd_per_1k":2000,"output_microusd_per_token":9}})
      priced = dreaming_config(%{"SYMMETRY_DREAM_MODEL_PRICING_JSON" => json})

      assert Pricing.resolve_rates(priced, "priced", strict?: true) == {:ok, {2, 9}}
      assert Pricing.resolve_rates(priced, "other", strict?: true) == {:error, :unknown_model_pricing}
      assert Pricing.resolve_rates([], "other", strict?: true) == {:error, :unknown_model_pricing}
    end
  end
end
