import type { Job, Project } from '@/types';

function artifactPath(resource: Project | Job, path: string): string {
  const instance = resource.metadata?.annotations?.['ebs.io/artifacts']?.trim();
  if (!instance || instance === 'default') return path;
  return /^art-[0-9]+$/.test(instance) ? `/${instance}${path}` : '';
}

export function projectRepoPath(project: Project): string {
  const name = project.metadata?.name;
  return name ? artifactPath(project, `/repositories/${encodeURIComponent(name)}/`) : '';
}

export function jobArtifactPath(project: string, job: Job): string {
  const name = job.metadata?.name;
  if (!project || !name) return '';

  // The Job keeps its original instance even if the project switches to a different one.
  return artifactPath(job, `/artifacts/v1/projects/${encodeURIComponent(project)}/jobs/${encodeURIComponent(name)}`);
}
