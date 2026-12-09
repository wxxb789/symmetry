defmodule SymmetryControl.Archive.Dreaming.ReqModel do
  @moduledoc """
  Default model adapter. It is inert until a Dream model endpoint and key are
  configured, so an unconfigured deployment never spends or publishes.
  """

  @behaviour SymmetryControl.Archive.Dreaming.Model

  @impl true
  def propose(payload) do
    config = Application.get_env(:symmetry_control, :dreaming, [])
    url = Keyword.get(config, :model_url)
    api_key = Keyword.get(config, :model_api_key)

    if is_nil(url) do
      {:error, :model_not_configured}
    else
      request = [
        json: payload,
        redirect: false,
        receive_timeout: Keyword.get(config, :model_timeout_ms, 60_000),
        headers: if(api_key, do: [{"authorization", "Bearer #{api_key}"}], else: [])
      ]

      case Req.post(url, request) do
        {:ok, %{status: status, body: body}} when status in 200..299 ->
          normalize(body)

        {:ok, %{status: status}} ->
          {:error, {:model_http_status, status}}

        {:error, reason} ->
          {:error, reason}
      end
    end
  end

  defp normalize(%{"notes" => notes} = body) when is_list(notes), do: {:ok, body}

  defp normalize(%{"choices" => [%{"message" => %{"content" => content}} | _]}) when is_binary(content) do
    case Jason.decode(content) do
      {:ok, %{"notes" => notes} = body} when is_list(notes) -> {:ok, body}
      _ -> {:error, :invalid_model_json}
    end
  end

  defp normalize(_body), do: {:error, :invalid_model_json}
end
