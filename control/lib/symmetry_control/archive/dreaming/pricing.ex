defmodule SymmetryControl.Archive.Dreaming.Pricing do
  @moduledoc """
  Unified Dream model pricing resolution, worst-case spend ceilings, and
  fixed-point `max_cost_microusd` wire-size convergence shared across
  `Dreaming` reservation/pre-dispatch, `Worker` settlement, and `ReqModel`
  egress preflight.
  """

  # Conservative worst-case pricing ceiling in microUSD per token
  # (defaults: $15 / 1M input tokens, $75 / 1M output tokens; 1 byte <= 1 token worst-case).
  @default_input_microusd_per_token 15
  @default_output_microusd_per_token 75
  @default_bytes_per_token 1

  @type rates :: {pos_integer(), pos_integer()}

  @doc """
  Unified pricing resolver shared by Dreaming reservation, pre-dispatch check,
  Worker usage settlement, and `ReqModel` egress preflight.

  Resolution order:
  1. If `:model_pricing` map is configured, `effective_model` MUST exist in it
     with positive integer input/output microUSD-per-token rates (fail closed
     with `{:error, :unknown_model_pricing}` otherwise).
  2. Else if explicit positive integer `:worst_case_input_microusd_per_token`
     and `:worst_case_output_microusd_per_token` rates are configured, use them
     (supports env-configured releases with `SYMMETRY_DREAM_MODEL_NAME` +
     `SYMMETRY_DREAM_INPUT_MICROUSD_PER_1K` / `OUTPUT_MICROUSD_PER_1K`).
  3. Else when `:model_url` is configured (live egress) or `strict?: true`,
     fail closed with `{:error, :unknown_model_pricing}` so no live model
     request can ever dispatch without explicit validated pricing.
  4. Else (inert/unconfigured test/dev reservation without a model URL),
     fall back to the conservative default ceiling (`15` / `75` microUSD/token).
  """
  @spec resolve_rates(keyword(), String.t() | nil, keyword()) ::
          {:ok, rates()} | {:error, :unknown_model_pricing}
  def resolve_rates(dream_config, effective_model \\ nil, opts \\ []) do
    pricing = Keyword.get(dream_config, :model_pricing)
    model_name = effective_model || Keyword.get(dream_config, :model_name)
    in_r = Keyword.get(dream_config, :worst_case_input_microusd_per_token)
    out_r = Keyword.get(dream_config, :worst_case_output_microusd_per_token)
    strict? = Keyword.get(opts, :strict?, not is_nil(Keyword.get(dream_config, :model_url)))

    cond do
      is_map(pricing) ->
        case is_binary(model_name) and model_name != "" and Map.get(pricing, model_name) do
          %{input_microusd_per_token: i, output_microusd_per_token: o}
          when is_integer(i) and i > 0 and is_integer(o) and o > 0 ->
            {:ok, {i, o}}

          {i, o} when is_integer(i) and i > 0 and is_integer(o) and o > 0 ->
            {:ok, {i, o}}

          _ ->
            {:error, :unknown_model_pricing}
        end

      is_integer(in_r) and in_r > 0 and is_integer(out_r) and out_r > 0 ->
        {:ok, {in_r, out_r}}

      strict? ->
        {:error, :unknown_model_pricing}

      true ->
        {:ok, {@default_input_microusd_per_token, @default_output_microusd_per_token}}
    end
  end

  @spec worst_case_rates(keyword()) :: rates()
  def worst_case_rates(dream_config \\ Application.get_env(:symmetry_control, :dreaming, [])) do
    case resolve_rates(dream_config, nil, strict?: false) do
      {:ok, rates} -> rates
      {:error, _} -> {@default_input_microusd_per_token, @default_output_microusd_per_token}
    end
  end

  @spec worst_case_attempt_microusd(non_neg_integer(), non_neg_integer(), keyword()) :: non_neg_integer()
  def worst_case_attempt_microusd(
        prompt_bytes,
        output_tokens,
        dream_config \\ Application.get_env(:symmetry_control, :dreaming, [])
      )
      when is_integer(prompt_bytes) and is_integer(output_tokens) do
    worst_case_attempt_microusd_with_rates(prompt_bytes, output_tokens, worst_case_rates(dream_config), dream_config)
  end

  @spec worst_case_attempt_microusd_with_rates(non_neg_integer(), non_neg_integer(), rates(), keyword()) ::
          non_neg_integer()
  def worst_case_attempt_microusd_with_rates(
        prompt_bytes,
        output_tokens,
        {in_rate, out_rate},
        dream_config \\ Application.get_env(:symmetry_control, :dreaming, [])
      )
      when is_integer(prompt_bytes) and is_integer(output_tokens) do
    bytes_per_token = max(Keyword.get(dream_config, :worst_case_bytes_per_token, @default_bytes_per_token), 1)
    est_in_tokens = div(prompt_bytes + bytes_per_token - 1, bytes_per_token)
    est_in_tokens * in_rate + max(output_tokens, 0) * out_rate
  end

  @doc """
  Iterates `max_cost_microusd` to an exact fixed point on the canonical wire JSON
  encoding. Fails closed with `{:error, :cost_convergence_failed}` if exact
  fixed-point equality is not reached within `max_iterations`, or
  `{:error, :unknown_model_pricing}` if model pricing cannot be resolved.
  """
  @spec resolve_fixed_point_prompt(map(), non_neg_integer(), non_neg_integer(), pos_integer()) ::
          {:ok, {map(), non_neg_integer(), non_neg_integer()}}
          | {:error, :cost_convergence_failed | :unknown_model_pricing}
  def resolve_fixed_point_prompt(base_prompt, floor_budget, max_out, max_iterations \\ 5)
      when is_map(base_prompt) and is_integer(max_iterations) and max_iterations >= 1 do
    dream_config = Application.get_env(:symmetry_control, :dreaming, [])

    with {:ok, rates} <- resolve_rates(dream_config, base_prompt["model"]) do
      do_resolve_fixed_point(base_prompt, floor_budget, max_out, rates, dream_config, max_iterations)
    end
  end

  defp do_resolve_fixed_point(prompt, floor_budget, max_out, rates, dream_config, attempts_left) do
    encoded_bytes = prompt |> Jason.encode!() |> byte_size()
    ceiling = worst_case_attempt_microusd_with_rates(encoded_bytes, max_out, rates, dream_config)
    reserved = max(floor_budget, ceiling)

    cond do
      prompt["max_cost_microusd"] == reserved ->
        {:ok, {prompt, encoded_bytes, reserved}}

      attempts_left <= 1 ->
        {:error, :cost_convergence_failed}

      true ->
        do_resolve_fixed_point(
          Map.put(prompt, "max_cost_microusd", reserved),
          floor_budget,
          max_out,
          rates,
          dream_config,
          attempts_left - 1
        )
    end
  end
end
