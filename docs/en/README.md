# EulerMaker Documentation

[中文](../zh/README.md) | English

EulerMaker organizes package builds for openEuler and derivative distributions, from Git source preparation to RPM builds, log inspection, and repository publication.

## Reading the documentation

| Documentation | Questions it answers |
| --- | --- |
| [Overview](overview/README.md) | What does EulerMaker provide, and how does a build progress? |
| [Concepts](concepts/README.md) | What do projects, snapshots, builds, tasks, and repositories represent? |
| [Architecture](design/architecture.md) | How are components organized, and how does the complete build lifecycle work? |
| [Kubernetes deployment](../../deploy/kubernetes/README.md) | How do you deploy components and configure networking and storage? |
| [Compose development environment](../../hacks/README.md) | How do you start a local development environment? |
| [ebsctl](../../tools/ebsctl/README.md) | How do you access the system from the command line? |
| [Release notes](../../CHANGELOG.en.md) | Which features, interfaces, and configuration settings change during an upgrade? |

Start with the overview, then read about [projects](concepts/projects.md), [sources and snapshots](concepts/sources.md), and [builds](concepts/builds.md).
Operators should also understand [component architecture](concepts/architecture.md), [scheduling and execution](concepts/scheduling.md), and [identity and permissions](concepts/access-control.md).

## Implementation and design

Concept guides explain the models and behavior needed to use the system. For field validation, controller state machines, and recovery mechanisms, continue to the [design-document index](design/README.md), organized by workflow with links to core designs and detailed references.
The Kubernetes and Compose guides above are in Chinese. For the design decisions behind deployment and CLI access, see [Kubernetes deployment](design/kubernetes-deployment.md) and [ebsctl](design/ebsctl.md).

## Maintaining documentation

Edit documentation in `docs/` and update the corresponding reading entry points when adding pages. Check content, links, and formatting before submitting changes.
See the [design-document index](design/README.md) for design-document structure and maintenance conventions.
