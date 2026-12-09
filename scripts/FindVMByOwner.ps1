param([string]$vmName, [string]$marker)
try {
  # Find the VM that CreateVM made for a ScvmmMachine, recognized by the marker in its description.
  $vms = @(Get-SCVirtualMachine -Name $vmName | Where-Object { $_.Description -and $_.Description.Contains($marker) })
  if ($vms.Count -eq 0) {
    return @{ Message = "No VM named $($vmName) owned by $($marker)" } | ConvertTo-Json -Compress
  }
  if ($vms.Count -gt 1) {
    throw "Found $($vms.Count) VMs named $($vmName) owned by $($marker) (IDs: $($vms.ID -join ', ')), remove the duplicates"
  }
  return VMToJson $vms[0]
} catch {
  ErrorToJson 'Find VM by owner' $_
}
