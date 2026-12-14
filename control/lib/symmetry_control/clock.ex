defmodule SymmetryControl.Clock do
  @moduledoc """
  The single wall clock for control-plane writes.

  PostgreSQL columns are `timestamptz`; every value Symmetry writes is truncated to
  microseconds so in-memory and persisted timestamps compare identically.
  """

  @spec now() :: DateTime.t()
  def now, do: DateTime.truncate(DateTime.utc_now(), :microsecond)
end
