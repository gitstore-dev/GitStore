---
apiVersion: catalog.gitstore.dev/v1beta1
kind: Product
metadata:
  name: macbook-pro-m4-max
  namespace: acme-store
  labels:
    gitstore.dev/brand: Apple
    gitstore.dev/tier: premium
  annotations:
    gitstore.dev/notes: flagship laptop
spec:
  title: MacBook Pro M4 Max
  categoryRef:
    kind: CategoryTaxonomy
    name: personal-computers
  tags: [laptop, apple-silicon, pro]
  options:
  - key: color
    inline:
      title: Colour
      dataType: Choice
      values:
      - {key: silver, title: Silver}
      - {key: space-black, title: Space Black}
  - key: ram
    inline:
      title: RAM
      dataType: Choice
      values:
      - {key: ram-36, title: 36GB}
      - {key: ram-64, title: 64GB}
      - {key: ram-128, title: 128GB}
  - key: storage
    inline:
      title: Storage
      dataType: Choice
      values:
      - {key: ssd-1tb, title: 1TB}
      - {key: ssd-2tb, title: 2TB}
      - {key: ssd-4tb, title: 4TB}
  media:
  - fileRef:
      kind: File
      name: hero-image
---

# MacBook Pro M4 Max

The most powerful MacBook Pro ever, featuring the M4 Max chip.
