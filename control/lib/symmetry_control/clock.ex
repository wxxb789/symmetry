defmodule SymmetryControl.Clock do
  @moduledoc """
  The single wall clock for control-plane writes.

  PostgreSQL columns are `timestamptz`; every value Symmetry writes is truncated to
  microseconds so in-memory and persisted timestamps compare identically.
  """

  @spec now() :: DateTime.t()
  if Mix.env() == :test do
    def now, do: Process.get(__MODULE__) || wall_time()

    @doc false
    def put_test_time(%DateTime{} = time), do: Process.put(__MODULE__, DateTime.truncate(time, :microsecond))

    @doc false
    def clear_test_time, do: Process.delete(__MODULE__)
  else
    def now, do: wall_time()
  end

  defp wall_time, do: DateTime.truncate(DateTime.utc_now(), :microsecond)
end
