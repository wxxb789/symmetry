defmodule SymmetryControl.Archive.Dreaming.ReqModel do
  @moduledoc """
  Default model adapter. It is inert until a Dream model endpoint and key are
  configured, so an unconfigured deployment never spends or publishes.

  Enforces explicit `max_tokens` output cap, bounded response body size
  (preventing memory exhaustion from huge responses), `redirect: false`, and
  per-attempt spend bounds derived from provider usage metadata.
  """

  @behaviour SymmetryControl.Archive.Dreaming.Model

  @default_max_output_tokens 8_000
  @default_max_response_bytes 128 * 1024

  @impl true
  def propose(payload) do
    config = Application.get_env(:symmetry_control, :dreaming, [])
    url = Keyword.get(config, :model_url)
    api_key = Keyword.get(config, :model_api_key)
    model_name = Keyword.get(config, :model_name)

    max_output_tokens =
      payload["max_output_tokens"] || Keyword.get(config, :max_output_tokens, @default_max_output_tokens)

    max_response_bytes = Keyword.get(config, :max_response_bytes, @default_max_response_bytes)
    max_cost_microusd = payload["max_cost_microusd"] || Keyword.get(config, :attempt_budget_microusd, 500_000)

    if is_nil(url) do
      {:error, :model_not_configured}
    else
      wire_payload =
        payload
        |> Map.put("max_tokens", max_output_tokens)
        |> Map.put("max_output_tokens", max_output_tokens)
        |> maybe_put_model(model_name)

      request =
        maybe_put_plug(
          [
            json: wire_payload,
            redirect: false,
            decode_body: false,
            receive_timeout: Keyword.get(config, :model_timeout_ms, 60_000),
            headers: if(api_key, do: [{"authorization", "Bearer #{api_key}"}], else: [])
          ],
          Keyword.get(config, :req_plug)
        )

      case Req.post(url, request) do
        {:ok, %{status: status, body: raw_body}} when status in 200..299 ->
          decode_bounded_response(raw_body, max_response_bytes, max_output_tokens, max_cost_microusd)

        {:ok, %{status: status}} ->
          {:error, {:model_http_status, status}}

        {:error, reason} ->
          {:error, reason}
      end
    end
  end

  defp maybe_put_model(payload, nil), do: payload
  defp maybe_put_model(payload, name), do: Map.put_new(payload, "model", name)

  defp maybe_put_plug(opts, nil), do: opts
  defp maybe_put_plug(opts, plug), do: Keyword.put(opts, :plug, plug)

  defp decode_bounded_response(raw_body, max_response_bytes, max_output_tokens, max_cost_microusd) do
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
          validate_usage_and_normalize(decoded, max_output_tokens, max_cost_microusd)

        _ ->
          {:error, :invalid_model_json}
      end
    end
  end

  defp validate_usage_and_normalize(body, max_output_tokens, max_cost_microusd) do
    usage = body["usage"]
    spend = compute_spend(body, usage)

    output_tokens =
      if is_map(usage),
        do: usage["completion_tokens"] || usage["output_tokens"] || 0,
        else: 0

    cond do
      is_integer(output_tokens) and output_tokens > max_output_tokens ->
        {:error, {:spend, spend || max_cost_microusd, :output_token_limit_exceeded}}

      is_integer(spend) and spend > max_cost_microusd ->
        {:error, {:spend, spend, :cost_limit_exceeded}}

      true ->
        case normalize(body) do
          {:ok, normalized} ->
            normalized =
              normalized
              |> maybe_put_spend(spend)
              |> maybe_put_usage(usage)

            {:ok, normalized}

          {:error, reason} ->
            if is_integer(spend) and spend > 0 do
              {:error, {:spend, spend, reason}}
            else
              {:error, reason}
            end
        end
    end
  end

  defp compute_spend(body, usage) do
    cond do
      is_integer(body["actual_spend_microusd"]) and body["actual_spend_microusd"] >= 0 ->
        body["actual_spend_microusd"]

      is_map(usage) ->
        in_tok = usage["prompt_tokens"] || usage["input_tokens"] || 0
        out_tok = usage["completion_tokens"] || usage["output_tokens"] || 0

        if is_integer(in_tok) and is_integer(out_tok) and in_tok + out_tok > 0 do
          in_tok * 3 + out_tok * 15
        end

      true ->
        nil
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
