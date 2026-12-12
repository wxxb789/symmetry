defmodule SymmetryControl.DnsClusterConfigTest do
  use ExUnit.Case, async: false

  @runtime Path.expand("../config/runtime.exs", __DIR__)
  @query "  symmetry-control-headless.symmetry.svc.cluster.local  "

  describe "DNS_CLUSTER_QUERY" do
    test "stays :ignore when unset" do
      assert dns_cluster_query(nil) == :ignore
    end

    test "stays :ignore when blank" do
      assert dns_cluster_query("") == :ignore
      assert dns_cluster_query("   ") == :ignore
    end

    test "becomes the trimmed DNS query when set" do
      assert dns_cluster_query(@query) == "symmetry-control-headless.symmetry.svc.cluster.local"
    end
  end

  test "test boots start no DNSCluster child and the endpoint binds every interface" do
    assert Application.get_env(:symmetry_control, :dns_cluster_query) == :ignore

    assert [{:undefined, :worker, [DNSCluster]}] =
             for(
               {id, pid, type, modules} <- Supervisor.which_children(SymmetryControl.Supervisor),
               id == DNSCluster,
               do: {pid, type, modules}
             )

    endpoint = Application.get_env(:symmetry_control, SymmetryControlWeb.Endpoint)
    assert endpoint[:http][:ip] == {0, 0, 0, 0}
  end

  defp dns_cluster_query(raw) do
    with_environment(%{"DNS_CLUSTER_QUERY" => raw}, fn ->
      @runtime
      |> Config.Reader.read!(env: :dev)
      |> Keyword.fetch!(:symmetry_control)
      |> Keyword.fetch!(:dns_cluster_query)
    end)
  end

  defp with_environment(overrides, fun) do
    previous = Map.new(overrides, fn {name, _value} -> {name, System.get_env(name)} end)
    Enum.each(overrides, fn {name, value} -> set_environment(name, value) end)

    try do
      fun.()
    after
      Enum.each(previous, fn {name, value} -> set_environment(name, value) end)
    end
  end

  defp set_environment(name, nil), do: System.delete_env(name)
  defp set_environment(name, value), do: System.put_env(name, value)
end
