defmodule SymmetryControl.RuntimeConfigTest do
  # async: false - evaluates config/runtime.exs under a mutated OS environment.
  use ExUnit.Case, async: false

  @runtime Path.expand("../config/runtime.exs", __DIR__)

  defp read(env, query) do
    previous = System.get_env("DNS_CLUSTER_QUERY")
    if query, do: System.put_env("DNS_CLUSTER_QUERY", query), else: System.delete_env("DNS_CLUSTER_QUERY")

    try do
      @runtime |> Config.Reader.read!(env: env) |> Keyword.fetch!(:symmetry_control)
    after
      if previous,
        do: System.put_env("DNS_CLUSTER_QUERY", previous),
        else: System.delete_env("DNS_CLUSTER_QUERY")
    end
  end

  test "DNS_CLUSTER_QUERY is trimmed, and unset or blank means :ignore" do
    for {raw, expected} <- [
          {nil, :ignore},
          {"", :ignore},
          {"   ", :ignore},
          {"  symmetry-headless.svc.cluster.local ", "symmetry-headless.svc.cluster.local"}
        ] do
      assert read(:dev, raw)[:dns_cluster_query] == expected
    end
  end

  test "without a query DNSCluster is an ignored child, and only dev binds loopback" do
    assert [{DNSCluster, :undefined, :worker, _}] =
             SymmetryControl.Supervisor |> Supervisor.which_children() |> Enum.filter(&match?({DNSCluster, _, _, _}, &1))

    assert read(:dev, nil)[SymmetryControlWeb.Endpoint][:http][:ip] == {127, 0, 0, 1}
    assert read(:test, nil)[SymmetryControlWeb.Endpoint][:http][:ip] == {0, 0, 0, 0}
  end
end
