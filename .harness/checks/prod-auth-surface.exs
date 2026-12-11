routes = SymmetryControlWeb.Router.__routes__() |> Enum.map(& &1.path)

if Code.ensure_loaded?(SymmetryControlWeb.DevAuthController) do
  raise "dev/test auth controller is present in a production build"
end

if Enum.any?(routes, &String.contains?(&1, "dev-login")) do
  raise "dev/test auth route is present in a production build"
end

if Enum.any?(routes, &String.starts_with?(&1, "/api/v1")) do
  raise "the retired api/v1 surface must not reach the router"
end

unless Code.ensure_loaded?(SymmetryControlWeb.Ingress) do
  raise "the bounded ingress plug is missing from the production build"
end

unless Code.ensure_loaded?(SymmetryControl.Accounts.EnrollmentReceipt) do
  raise "the enrollment receipt boundary is missing from the production build"
end

IO.puts("prod auth surface: dev bypass absent; api/v1 retired before parsing; bounded ingress present")
