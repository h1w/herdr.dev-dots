export function selectedMachine(spaces) {
  return spaces.find((space) => space.active)?.machine ?? null;
}

export function machineSpaces(spaces, machine = selectedMachine(spaces)) {
  return spaces.filter((space) => (space.machine ?? null) === machine);
}

export function machineTerminals(terminals, machine) {
  return terminals.filter(({ address }) => {
    const slash = address.indexOf("/");
    return (slash < 0 ? null : address.slice(0, slash)) === machine;
  });
}
