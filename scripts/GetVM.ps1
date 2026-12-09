param($id)
try {
  $vm = Get-SCVirtualMachine | Where-Object ID -eq $id
  if (-not $vm) {
    return @{ Message = "VM with id $($id) not found" } | convertto-json
  }
  return VMToJson $vm
} catch {
  ErrorToJson 'Get VM' $_
}
