defmodule SymmetryControl.Execution.Fence.Lease do
  @moduledoc """
  Run lease liveness, as a value predicate and as its Ecto query counterpart.

  A leaf module with no dependencies: `require` it for `live_lease_where/2`.
  Requiring `SymmetryControl.Execution.Fence` instead would make the caller recompile
  with everything the Fence reaches at runtime.
  """

  @doc "A run lease is live through its exact expiry instant."
  @spec lease_live?(DateTime.t(), DateTime.t()) :: boolean()
  def lease_live?(expires_at, now), do: DateTime.compare(now, expires_at) != :gt

  @doc "SQL counterpart of `lease_live?/2` for Ecto query predicates."
  defmacro live_lease_where(expires_at, now) do
    quote do: unquote(expires_at) >= unquote(now)
  end
end
