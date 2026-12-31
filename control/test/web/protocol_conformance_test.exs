defmodule SymmetryControlWeb.ProtocolConformanceTest do
  use ExUnit.Case, async: true

  alias SymmetryControl.Contracts
  alias SymmetryControlWeb.Protocol

  test "compiled router routes are exactly the manifest operations, with no cutover routes" do
    routes =
      SymmetryControlWeb.Router
      |> Phoenix.Router.routes()
      |> Enum.map(fn route ->
        path = String.replace(route.path, ~r/[:*]([a-z_]+)/, "{\\1}")
        String.upcase(to_string(route.verb)) <> " " <> path
      end)

    assert Enum.sort(routes) == Enum.sort(Protocol.route_keys())
    refute Enum.any?(routes, &String.contains?(&1, "/cutover"))
  end

  test "every manifest request, response and channel schema is compiled" do
    schemas = Contracts.schemas!()

    referenced =
      Enum.flat_map(Protocol.operations(), fn operation ->
        responses = Enum.map(operation["responses"] || [], & &1["schema"])
        [operation["request_schema"], get_in(operation, ["response", "schema"]) | responses]
      end)

    channel_schemas =
      Enum.flat_map(Protocol.channels(), fn {topic, channel} ->
        inbound = Enum.map(channel["inbound"], &Protocol.channel_event_schema(topic, &1["event"]))
        assert Enum.all?(inbound, &is_binary/1), "#{topic} has an inbound event without a schema"
        inbound ++ [get_in(channel, ["join", "request"]), get_in(channel, ["join", "reply"])]
      end)

    missing = (referenced ++ channel_schemas) |> Enum.reject(&is_nil/1) |> Enum.reject(&Map.has_key?(schemas, &1))

    assert missing == []
    assert Protocol.channels() |> Map.keys() |> Enum.sort() == ["fleet:*", "session:*", "workroom:*"]
  end
end
