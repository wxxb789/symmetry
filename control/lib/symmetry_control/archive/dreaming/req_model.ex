defmodule SymmetryControl.Archive.Dreaming.ReqModel do
  @moduledoc """
  Default model adapter. It is inert until a Dream model endpoint and key are
  configured, so an unconfigured deployment never spends or publishes.

  Adapter boundary:
  - Control enforces local request/response accounting, hard input/response byte
    caps (`max_input_bytes`, `max_response_bytes`), `redirect: false`, explicit
    model-pricing lookup (rejecting unconfigured/unknown `model_name` when
    `:model_pricing` is configured or missing rates), and durable pre-egress
    reservation ceilings (`max_cost_microusd`).
  - Provider-side token/cost cap enforcement (`max_tokens`, `max_output_tokens`,
    `max_completion_tokens`, `max_cost_microusd`) is an adapter contract with
    the configured endpoint that Control verifies on response; Control NEVER
    treats post-response usage checks as provider-side prevention and always
    books at least the higher of verified usage or reported spend.
  """

  @behaviour SymmetryControl.Archive.Dreaming.Model

  @default_max_output_tokens 8_000
  @default_max_input_bytes 192 * 1024
  @default_max_response_bytes 128 * 1024

  @impl true
  def propose(payload) do
    config = Application.get_env(:symmetry_control, :dreaming, [])
    url = Keyword.get(config, :model_url)
    api_key = Keyword.get(config, :model_api_key)
    model_name = Keyword.get(config, :model_name)

    max_output_tokens =
      payload["max_output_tokens"] || Keyword.get(config, :max_output_tokens, @default_max_output_tokens)

    max_input_bytes = Keyword.get(config, :max_input_bytes, @default_max_input_bytes)
    max_response_bytes = Keyword.get(config, :max_response_bytes, @default_max_response_bytes)
    max_cost_microusd = payload["max_cost_microusd"] || Keyword.get(config, :attempt_budget_microusd, 500_000)

    if is_nil(url) do
      {:error, :model_not_configured}
    else
      effective_model = payload["model"] || model_name

      case resolve_model_rates(config, effective_model) do
        {:error, reason} ->
          {:error, {:spend, 0, reason}}

        {:ok, {in_rate, out_rate}} ->
          wire_payload =
            payload
            |> Map.put("max_tokens", max_output_tokens)
            |> Map.put("max_output_tokens", max_output_tokens)
            |> Map.put("max_completion_tokens", max_output_tokens)
            |> maybe_put_model(model_name)

          encoded_body = Jason.encode!(wire_payload)
          worst_case_cost = compute_worst_case_cost(config, byte_size(encoded_body), max_output_tokens, in_rate, out_rate)

          cond do
            byte_size(encoded_body) > max_input_bytes ->
              # Rejected before sending any bytes to the provider: zero provider spend.
              {:error, {:spend, 0, :input_budget_exceeded}}

            worst_case_cost > max_cost_microusd ->
              # NEVER silently raise the cost ceiling above the durable reservation.
              {:error, {:spend, 0, :cost_limit_exceeded}}

            true ->
              dispatch_http(
                url,
                api_key,
                config,
                encoded_body,
                max_response_bytes,
                max_output_tokens,
                max_cost_microusd,
                worst_case_cost,
                {in_rate, out_rate}
              )
          end
      end
    end
  end

  defp dispatch_http(
         url,
         api_key,
         config,
         encoded_body,
         max_response_bytes,
         max_output_tokens,
         max_cost_microusd,
         worst_case_cost,
         rates
       ) do
    headers =
      [{"content-type", "application/json"}] ++
        if(api_key, do: [{"authorization", "Bearer #{api_key}"}], else: [])

    into_fun = fn {:data, chunk}, {req, resp} ->
      prev_bytes = Req.Response.get_private(resp, :stream_bytes, 0)
      next_bytes = prev_bytes + byte_size(chunk)

      if next_bytes > max_response_bytes do
        resp =
          resp
          |> Req.Response.put_private(:response_too_large, true)
          |> Map.put(:body, "")

        {:halt, {req, resp}}
      else
        chunks = Req.Response.get_private(resp, :stream_chunks, [])

        resp =
          resp
          |> Req.Response.put_private(:stream_bytes, next_bytes)
          |> Req.Response.put_private(:stream_chunks, [chunk | chunks])

        {:cont, {req, resp}}
      end
    end

    request =
      maybe_put_plug(
        [
          body: encoded_body,
          headers: headers,
          redirect: false,
          decode_body: false,
          into: into_fun,
          receive_timeout: Keyword.get(config, :model_timeout_ms, 60_000)
        ],
        Keyword.get(config, :req_plug)
      )

    case Req.post(url, request) do
      {:ok, resp} ->
        cond do
          Req.Response.get_private(resp, :response_too_large, false) ->
            {:error, {:spend, max_cost_microusd, :response_too_large}}

          resp.status in 200..299 ->
            raw_body =
              resp
              |> Req.Response.get_private(:stream_chunks, [])
              |> Enum.reverse()
              |> IO.iodata_to_binary()

            decode_bounded_response(
              raw_body,
              max_response_bytes,
              max_output_tokens,
              max_cost_microusd,
              worst_case_cost,
              rates
            )

          true ->
            {:error, {:model_http_status, resp.status}}
        end

      {:error, reason} ->
        {:error, reason}
    end
  end

  # Reject unknown or unconfigured model pricing before making any HTTP call.
  # When `:model_pricing` (a map of model_name => %{input_microusd_per_token: pos, output_microusd_per_token: pos})
  # is configured, or when a concrete `model_name` is set without matching
  # pricing/explicit rates, fail closed with `{:error, :unknown_model_pricing}`.
  defp resolve_model_rates(config, effective_model) do
    pricing = Keyword.get(config, :model_pricing)

    cond do
      is_map(pricing) ->
        case effective_model && Map.get(pricing, effective_model) do
          %{input_microusd_per_token: in_r, output_microusd_per_token: out_r}
          when is_integer(in_r) and in_r > 0 and is_integer(out_r) and out_r > 0 ->
            {:ok, {in_r, out_r}}

          {in_r, out_r} when is_integer(in_r) and in_r > 0 and is_integer(out_r) and out_r > 0 ->
            {:ok, {in_r, out_r}}

          _ ->
            {:error, :unknown_model_pricing}
        end

      is_binary(effective_model) and effective_model != "" ->
        {:error, :unknown_model_pricing}

      true ->
        in_r = Keyword.get(config, :worst_case_input_microusd_per_token)
        out_r = Keyword.get(config, :worst_case_output_microusd_per_token)

        if is_integer(in_r) and in_r > 0 and is_integer(out_r) and out_r > 0 do
          {:ok, {in_r, out_r}}
        else
          {:error, :unknown_model_pricing}
        end
    end
  end

  defp compute_worst_case_cost(config, prompt_bytes, output_tokens, in_rate, out_rate) do
    bytes_per_token = max(Keyword.get(config, :worst_case_bytes_per_token, 1), 1)
    est_in_tokens = div(prompt_bytes + bytes_per_token - 1, bytes_per_token)
    est_in_tokens * in_rate + max(output_tokens, 0) * out_rate
  end

  defp maybe_put_model(payload, nil), do: payload
  defp maybe_put_model(payload, name), do: Map.put_new(payload, "model", name)

  defp maybe_put_plug(opts, nil), do: opts
  defp maybe_put_plug(opts, plug), do: Keyword.put(opts, :plug, plug)

  defp decode_bounded_response(raw_body, max_response_bytes, max_output_tokens, max_cost_microusd, worst_case_cost, rates) do
    raw =
      cond do
        is_binary(raw_body) -> raw_body
        is_map(raw_body) -> Jason.encode!(raw_body)
        true -> ""
      end

    if byte_size(raw) > max_response_bytes do
      {:error, {:spend, max_cost_microusd, :response_too_large}}
    else
      case Jason.decode(raw) do
        {:ok, decoded} when is_map(decoded) ->
          validate_usage_and_normalize(decoded, max_output_tokens, max_cost_microusd, worst_case_cost, rates)

        _ ->
          {:error, :invalid_model_json}
      end
    end
  end

  defp validate_usage_and_normalize(body, max_output_tokens, max_cost_microusd, worst_case_cost, rates) do
    usage = body["usage"]
    {spend, usage_verified?} = compute_spend(body, usage, worst_case_cost, rates)

    output_tokens =
      if is_map(usage),
        do: usage["completion_tokens"] || usage["output_tokens"] || 0,
        else: 0

    cond do
      is_integer(output_tokens) and output_tokens > max_output_tokens ->
        {:error, {:spend, max(spend, max_cost_microusd), :output_token_limit_exceeded}}

      spend > max_cost_microusd ->
        {:error, {:spend, spend, :cost_limit_exceeded}}

      true ->
        case normalize(body) do
          {:ok, normalized} ->
            normalized =
              normalized
              |> maybe_put_spend(spend)
              |> maybe_put_usage(usage)
              |> Map.put("usage_verified", usage_verified?)

            {:ok, normalized}

          {:error, reason} ->
            {:error, {:spend, max(spend, worst_case_cost), reason}}
        end
    end
  end

  # Never trust an unverified/self-reported low `actual_spend_microusd` to undercut
  # the conservative worst-case pricing bound. Compute spend from verified token
  # counts with configured worst-case rates when available; otherwise conservatively
  # book at least `worst_case_cost`.
  defp compute_spend(body, usage, worst_case_cost, {in_rate, out_rate}) do
    reported =
      if is_integer(body["actual_spend_microusd"]) and body["actual_spend_microusd"] >= 0,
        do: body["actual_spend_microusd"]

    usage_cost =
      if is_map(usage) do
        in_tok = usage["prompt_tokens"] || usage["input_tokens"]
        out_tok = usage["completion_tokens"] || usage["output_tokens"]

        if is_integer(in_tok) and in_tok >= 0 and is_integer(out_tok) and out_tok >= 0 and in_tok + out_tok > 0 do
          in_tok * in_rate + out_tok * out_rate
        end
      end

    cond do
      is_integer(usage_cost) and is_integer(reported) ->
        {max(usage_cost, reported), true}

      is_integer(usage_cost) ->
        {usage_cost, true}

      is_integer(reported) ->
        {max(reported, worst_case_cost), false}

      true ->
        {worst_case_cost, false}
    end
  end

  defp maybe_put_spend(map, nil), do: map
  defp maybe_put_spend(map, spend), do: Map.put(map, "actual_spend_microusd", spend)

  defp maybe_put_usage(map, nil), do: map
  defp maybe_put_usage(map, usage), do: Map.put_new(map, "usage", usage)

  defp normalize(%{"notes" => notes} = body) when is_list(notes), do: {:ok, body}

  defp normalize(%{"choices" => [%{"message" => %{"content" => content}} | _]}) when is_binary(content) do
    case Jason.decode(content) do
      {:ok, %{"notes" => notes} = body} when is_list(notes) -> {:ok, body}
      _ -> {:error, :invalid_model_json}
    end
  end

  defp normalize(_body), do: {:error, :invalid_model_json}
end
